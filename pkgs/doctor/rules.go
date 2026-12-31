package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type severity string

const (
	severityError severity = "error"
	severityWarn  severity = "warn"
	severityInfo  severity = "info"
)

type finding struct {
	Rule     string   `json:"rule"`
	Severity severity `json:"severity"`
	File     string   `json:"file"`
	Line     int      `json:"line,omitzero"`
	Job      string   `json:"job,omitzero"`
	Message  string   `json:"message"`
	Hint     string   `json:"hint,omitzero"`
}

// knownReusableWorkflows lists every reusable-<name>.yml maintained in kachick/workflows.
// TestKnownCatalogMatchesWorkflows verifies this map stays in sync with .github/workflows/reusable-*.yml.
var knownReusableWorkflows = map[string]bool{
	"automerge":            true,
	"betterleaks":          true,
	"bump-flake-lock":      true,
	"cleanup-ghcr":         true,
	"cleanup-ghcr-staging": true,
	"minimize-pr-comments": true,
	"nix-diff-closures":    true,
}

var (
	remoteReusablePattern = regexp.MustCompile(`^kachick/workflows/\.github/workflows/reusable-([^@]+)\.ya?ml(?:@(.+))?$`)
	localReusablePattern  = regexp.MustCompile(`^\$/\.github/workflows/reusable-(.+)\.ya?ml$`)
	secretRefPattern      = regexp.MustCompile(`\$\{\{\s*secrets\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)
)

type reusableRef struct {
	Name  string
	Ref   string
	Local bool
}

func parseReusableRef(uses string, allowLocal bool) (reusableRef, bool) {
	if matches := remoteReusablePattern.FindStringSubmatch(uses); len(matches) >= 2 {
		ref := ""
		if len(matches) >= 3 {
			ref = matches[2]
		}
		return reusableRef{Name: matches[1], Ref: ref}, true
	}
	if allowLocal {
		if matches := localReusablePattern.FindStringSubmatch(uses); len(matches) >= 2 {
			return reusableRef{Name: matches[1], Local: true}, true
		}
	}
	return reusableRef{}, false
}

func isWorkflowsRepo(repoRoot string) bool {
	data, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) == "module github.com/kachick/workflows" {
			return true
		}
	}
	return false
}

func hasGoSum(repoRoot string) bool {
	found := false
	_ = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, relErr := filepath.Rel(repoRoot, path)
		if relErr != nil {
			return nil
		}
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "result" || name == "dist" {
				return filepath.SkipDir
			}
			// Keep scan fast by checking root and immediate subdirectories (e.g. cmd/*/go.sum).
			if strings.Count(rel, string(filepath.Separator)) >= 2 {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "go.sum" {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

type envUsage struct {
	File        string
	Line        int
	Job         string
	Environment string
	SecretRefs  []string
}

type scanResult struct {
	WorkflowsChecked int
	CallerJobs       int
	Findings         []finding
	EnvUsages        []envUsage
}

func scanRepo(repoRoot string) (*scanResult, error) {
	workflowDir := filepath.Join(repoRoot, ".github", "workflows")
	entries, err := os.ReadDir(workflowDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", workflowDir, err)
	}

	allowLocal := isWorkflowsRepo(repoRoot)
	repoHasGoSum := hasGoSum(repoRoot)

	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			continue
		}
		if strings.HasPrefix(name, "reusable-") {
			continue
		}
		files = append(files, name)
	}
	sort.Strings(files)

	result := &scanResult{}
	for _, name := range files {
		relPath := filepath.ToSlash(filepath.Join(".github", "workflows", name))
		content, err := os.ReadFile(filepath.Join(workflowDir, name))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", relPath, err)
		}

		doc, err := parseWorkflow(relPath, string(content))
		if err != nil {
			return nil, err
		}

		var matchedJobs []struct {
			job *jobDef
			ref reusableRef
		}
		for _, job := range doc.Jobs {
			if ref, ok := parseReusableRef(job.Uses, allowLocal); ok {
				matchedJobs = append(matchedJobs, struct {
					job *jobDef
					ref reusableRef
				}{job: job, ref: ref})
			}
		}

		if len(matchedJobs) == 0 {
			continue
		}

		result.WorkflowsChecked++
		result.CallerJobs += len(matchedJobs)

		// Workflow-level dangerous trigger check for any caller of kachick/workflows.
		for _, dangerous := range []string{"pull_request_target", "workflow_run"} {
			if line, ok := doc.Triggers[dangerous]; ok {
				result.Findings = append(result.Findings, finding{
					Rule:     "dangerous-trigger",
					Severity: severityError,
					File:     doc.File,
					Line:     line,
					Message:  fmt.Sprintf("workflow uses dangerous trigger %q with kachick/workflows", dangerous),
					Hint:     "Use schedule, workflow_dispatch, push, or pull_request instead; reusable workflows refuse pull_request_target and workflow_run.",
				})
			}
		}

		needsScheduleChecks := false
		for _, m := range matchedJobs {
			job := m.job
			ref := m.ref

			if !knownReusableWorkflows[ref.Name] {
				result.Findings = append(result.Findings, finding{
					Rule:     "unknown-reusable-workflow",
					Severity: severityError,
					File:     doc.File,
					Line:     job.UsesLine,
					Job:      job.ID,
					Message:  fmt.Sprintf("unknown reusable workflow %q", ref.Name),
					Hint:     "Check docs/onboarding.md in kachick/workflows for available reusable workflows.",
				})
				continue
			}

			switch ref.Name {
			case "automerge":
				needsScheduleChecks = true
				checkAutomergeJob(doc, job, result)
			case "betterleaks":
				checkBetterleaksJob(repoRoot, doc, job, result)
			case "bump-flake-lock":
				needsScheduleChecks = true
				checkBumpFlakeLockJob(doc, job, repoHasGoSum, result)
			}

			if envKV, ok := job.With["environment"]; ok && strings.TrimSpace(envKV.Value) != "" {
				result.EnvUsages = append(result.EnvUsages, envUsage{
					File:        doc.File,
					Line:        envKV.Line,
					Job:         job.ID,
					Environment: strings.TrimSpace(envKV.Value),
					SecretRefs:  extractSecretRefs(job),
				})
			}
		}

		if needsScheduleChecks {
			for _, sched := range doc.Schedules {
				if sched.Timezone == "" {
					result.Findings = append(result.Findings, finding{
						Rule:     "schedule-missing-timezone",
						Severity: severityInfo,
						File:     doc.File,
						Line:     sched.Line,
						Message:  fmt.Sprintf("schedule cron %q has no explicit timezone", sched.Cron),
						Hint:     "Add `timezone: 'Asia/Tokyo'` (or another IANA timezone) to avoid UTC offset mistakes.",
					})
				}
			}

			allJobsHaveConcurrency := true
			for _, m := range matchedJobs {
				if !m.job.HasConcurrency {
					allJobsHaveConcurrency = false
					break
				}
			}
			if !doc.HasConcurrency && !allJobsHaveConcurrency {
				result.Findings = append(result.Findings, finding{
					Rule:     "missing-concurrency",
					Severity: severityWarn,
					File:     doc.File,
					Line:     1,
					Message:  "scheduled bot workflow has no concurrency group",
					Hint:     "Add top-level `concurrency` with `group: ${{ github.workflow }}-${{ github.ref }}` and `cancel-in-progress: false`.",
				})
			}
		}
	}

	sortFindings(result.Findings)
	return result, nil
}

func effectivePermission(doc *workflowDoc, job *jobDef, scope string) string {
	if job.HasPermissions {
		if v, ok := job.Permissions[scope]; ok {
			return v
		}
		if job.PermissionsScalar == "read-all" {
			return "read"
		}
		if job.PermissionsScalar == "write-all" {
			return "write"
		}
		return ""
	}
	if doc.HasPermissions {
		if v, ok := doc.Permissions[scope]; ok {
			return v
		}
		if doc.PermissionsScalar == "read-all" {
			return "read"
		}
		if doc.PermissionsScalar == "write-all" {
			return "write"
		}
	}
	return ""
}

func hasReadPermission(level string) bool {
	return level == "read" || level == "write"
}

func checkAutomergeJob(doc *workflowDoc, job *jobDef, result *scanResult) {
	if envKV, ok := job.With["environment"]; !ok || strings.TrimSpace(envKV.Value) == "" {
		result.Findings = append(result.Findings, finding{
			Rule:     "automerge-missing-environment",
			Severity: severityWarn,
			File:     doc.File,
			Line:     job.Line,
			Job:      job.ID,
			Message:  "reusable-automerge job does not set `with.environment`",
			Hint:     "Create a main-only GitHub Environment (for example `bot`), move APP_PRIVATE_KEY and GEMINI_API_KEY there, and pass `environment: bot` (skip on private repos using GitHub Free).",
		})
	}

	if prLine, ok := doc.Triggers["pull_request"]; ok {
		result.Findings = append(result.Findings, finding{
			Rule:     "automerge-pull-request-trigger",
			Severity: severityWarn,
			File:     doc.File,
			Line:     prLine,
			Job:      job.ID,
			Message:  "automerge workflow triggers on `pull_request`",
			Hint:     "Same-repo pull requests can access repository secrets and fail main-only environment rules. Use `schedule`, `workflow_dispatch`, and optionally `push` on `main`.",
		})
	}

	if llmVeto, ok := job.With["llm-veto"]; ok && strings.EqualFold(llmVeto.Value, "true") {
		if !job.SecretsInherit {
			if sec, hasSec := job.Secrets["GEMINI_API_KEY"]; !hasSec || strings.TrimSpace(sec.Value) == "" {
				result.Findings = append(result.Findings, finding{
					Rule:     "automerge-llm-veto-missing-secret",
					Severity: severityError,
					File:     doc.File,
					Line:     llmVeto.Line,
					Job:      job.ID,
					Message:  "`with.llm-veto` is true, but `secrets.GEMINI_API_KEY` is not passed",
					Hint:     "Pass `GEMINI_API_KEY: ${{ secrets.GEMINI_API_KEY }}` under `secrets:` or disable `llm-veto`.",
				})
			}
		}
	}

	var missingPerms []string
	for _, scope := range []string{"pull-requests", "checks", "statuses"} {
		if !hasReadPermission(effectivePermission(doc, job, scope)) {
			missingPerms = append(missingPerms, scope+": read")
		}
	}
	if len(missingPerms) > 0 {
		result.Findings = append(result.Findings, finding{
			Rule:     "automerge-missing-read-permissions",
			Severity: severityError,
			File:     doc.File,
			Line:     job.Line,
			Job:      job.ID,
			Message:  fmt.Sprintf("automerge caller is missing read permissions required by the plan step: %s", strings.Join(missingPerms, ", ")),
			Hint:     "Grant `pull-requests: read`, `checks: read`, and `statuses: read` at workflow or job level.",
		})
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func hasLegacyBetterleaksAllowlist(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "[allowlist]" || line == "[[allowlists]]" || strings.HasPrefix(line, "[allowlist.") || strings.HasPrefix(line, "[[allowlists.") {
			return true
		}
	}
	return false
}

func checkBetterleaksJob(repoRoot string, doc *workflowDoc, job *jobDef, result *scanResult) {
	if kv, ok := job.With["betterleaks-version"]; ok {
		result.Findings = append(result.Findings, finding{
			Rule:     "betterleaks-removed-version-input",
			Severity: severityError,
			File:     doc.File,
			Line:     kv.Line,
			Job:      job.ID,
			Message:  "reusable-betterleaks job passes removed `with.betterleaks-version` input",
			Hint:     "Remove `betterleaks-version`; reusable-betterleaks now uses the Nix-built betterleaks v2 package from kachick/workflows.",
		})
	}

	configPathKV, hasConfigPath := job.With["config-path"]
	configPathVal := strings.TrimSpace(configPathKV.Value)
	rootConfig := filepath.Join(repoRoot, ".betterleaks.toml")
	if (!hasConfigPath || configPathVal == "") && fileExists(rootConfig) {
		result.Findings = append(result.Findings, finding{
			Rule:     "betterleaks-missing-config-path",
			Severity: severityWarn,
			File:     doc.File,
			Line:     job.Line,
			Job:      job.ID,
			Message:  "repository has `.betterleaks.toml`, but reusable-betterleaks job does not set `with.config-path`",
			Hint:     "betterleaks v2 no longer auto-loads `.betterleaks.toml`; pass `config-path: '.betterleaks.toml'` or migrate to `.betterleaksignore`.",
		})
	}

	ignoreFileKV, hasIgnoreFile := job.With["ignore-file"]
	if (!hasIgnoreFile || strings.TrimSpace(ignoreFileKV.Value) == "") && fileExists(filepath.Join(repoRoot, ".betterleaksignore")) {
		result.Findings = append(result.Findings, finding{
			Rule:     "betterleaks-missing-ignore-file",
			Severity: severityWarn,
			File:     doc.File,
			Line:     job.Line,
			Job:      job.ID,
			Message:  "repository has `.betterleaksignore`, but reusable-betterleaks job does not set `with.ignore-file`",
			Hint:     "betterleaks v2 no longer auto-loads `.betterleaksignore`; pass `ignore-file: '.betterleaksignore'`.",
		})
	}

	checkConfigRel := ""
	checkConfigAbs := ""
	checkLine := job.Line
	if hasConfigPath && configPathVal != "" {
		cleanRel := filepath.Clean(configPathVal)
		if !filepath.IsAbs(cleanRel) && cleanRel != ".." && !strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
			checkConfigRel = filepath.ToSlash(cleanRel)
			checkConfigAbs = filepath.Join(repoRoot, cleanRel)
			checkLine = configPathKV.Line
		}
	} else if fileExists(rootConfig) {
		checkConfigRel = ".betterleaks.toml"
		checkConfigAbs = rootConfig
	}
	if checkConfigAbs != "" && hasLegacyBetterleaksAllowlist(checkConfigAbs) {
		result.Findings = append(result.Findings, finding{
			Rule:     "betterleaks-legacy-allowlist",
			Severity: severityError,
			File:     doc.File,
			Line:     checkLine,
			Job:      job.ID,
			Message:  fmt.Sprintf("betterleaks config %q uses removed v1 `[allowlist]` syntax", checkConfigRel),
			Hint:     "Migrate `[allowlist]` to a top-level v2 `filter` expression or value-based SHA-256 fingerprints in `.betterleaksignore`.",
		})
	}
}

func checkBumpFlakeLockJob(doc *workflowDoc, job *jobDef, repoHasGoSum bool, result *scanResult) {
	if envKV, ok := job.With["environment"]; !ok || strings.TrimSpace(envKV.Value) == "" {
		result.Findings = append(result.Findings, finding{
			Rule:     "bump-missing-environment",
			Severity: severityWarn,
			File:     doc.File,
			Line:     job.Line,
			Job:      job.ID,
			Message:  "reusable-bump-flake-lock job does not set `with.environment`",
			Hint:     "Create a main-only GitHub Environment (for example `bot`), move APP_PRIVATE_KEY there, and pass `environment: bot` (skip on private repos using GitHub Free).",
		})
	}

	if repoHasGoSum {
		if gate, ok := job.With["fail-on-go-sum-change"]; !ok || !strings.EqualFold(gate.Value, "true") {
			result.Findings = append(result.Findings, finding{
				Rule:     "bump-missing-fail-on-go-sum-change",
				Severity: severityWarn,
				File:     doc.File,
				Line:     job.Line,
				Job:      job.ID,
				Message:  "repository has `go.sum`, but `with.fail-on-go-sum-change` is not true",
				Hint:     "Set `fail-on-go-sum-change: true` so Go dependency checksum updates stop for review instead of auto-merging.",
			})
		}
	}
}

func extractSecretRefs(job *jobDef) []string {
	seen := make(map[string]bool)
	var refs []string
	for _, kv := range job.Secrets {
		matches := secretRefPattern.FindAllStringSubmatch(kv.Value, -1)
		for _, m := range matches {
			if len(m) >= 2 && !seen[m[1]] {
				seen[m[1]] = true
				refs = append(refs, m[1])
			}
		}
	}
	sort.Strings(refs)
	return refs
}

func severityRank(s severity) int {
	switch s {
	case severityError:
		return 0
	case severityWarn:
		return 1
	default:
		return 2
	}
}

func sortFindings(findings []finding) {
	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		if severityRank(findings[i].Severity) != severityRank(findings[j].Severity) {
			return severityRank(findings[i].Severity) < severityRank(findings[j].Severity)
		}
		return findings[i].Rule < findings[j].Rule
	})
}
