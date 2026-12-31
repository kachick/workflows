package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/kachick/workflows/internal/leakcheck"
	"github.com/kachick/workflows/internal/workflowmeta"
)

const (
	ModeAll   = "all"
	ModePlan  = "plan"
	ModeApply = "apply"

	packageAttr          = "betterleaks"
	packageFilePath      = "pkgs/betterleaks/package.nix"
	upstreamReleasesPath = "repos/betterleaks/betterleaks/releases?per_page=30"
	defaultMinReleaseAge = 72 * time.Hour
)

type Config struct {
	Mode          string
	PlanFile      string
	BranchName    string
	MinReleaseAge time.Duration
	GitUserName   string
	GitUserEmail  string
}

type ExecutionPlan struct {
	HasChanges    bool   `json:"hasChanges"`
	DefaultBranch string `json:"defaultBranch,omitempty"`
	HeadCommit    string `json:"headCommit,omitempty"`
	OldVersion    string `json:"oldVersion,omitempty"`
	NewVersion    string `json:"newVersion,omitempty"`
	PRTitle       string `json:"prTitle,omitempty"`
	PRBody        string `json:"prBody,omitempty"`
}

type commandRunner interface {
	Run(ctx context.Context, env []string, name string, args ...string) error
	Output(ctx context.Context, env []string, name string, args ...string) (string, error)
}

type defaultCommandRunner struct{}

func (defaultCommandRunner) Run(ctx context.Context, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func (defaultCommandRunner) Output(ctx context.Context, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if err := workflowmeta.VerifyEnv(); err != nil {
		return err
	}

	cfg, err := parseConfig(args)
	if err != nil {
		return err
	}

	runner := defaultCommandRunner{}
	checker := &leakcheck.BetterleaksChecker{}

	if cfg.Mode == ModeApply {
		plan, err := readPlanFile(cfg.PlanFile)
		if err != nil {
			return err
		}
		return applyUpdate(ctx, cfg, runner, plan, defaultRandomHex6)
	}

	if cfg.Mode == ModePlan {
		plan, err := planUpdate(ctx, cfg, runner, checker, time.Now)
		if err != nil {
			return err
		}
		if err := writePlanFile(cfg.PlanFile, plan); err != nil {
			return err
		}
		if err := writeGitHubOutput("has_actions", strconv.FormatBool(plan.HasChanges)); err != nil {
			return fmt.Errorf("failed to write GITHUB_OUTPUT: %w", err)
		}
		return nil
	}

	plan, err := planUpdate(ctx, cfg, runner, checker, time.Now)
	if err != nil {
		return err
	}
	return applyUpdate(ctx, cfg, runner, plan, defaultRandomHex6)
}

func parseConfig(args []string) (*Config, error) {
	fs := flag.NewFlagSet("update-betterleaks", flag.ContinueOnError)
	cfg := &Config{}
	fs.StringVar(&cfg.Mode, "mode", ModeAll, "Execution mode (all, plan, or apply)")
	fs.StringVar(&cfg.PlanFile, "plan-file", "", "Path to JSON plan file for plan/apply modes")
	fs.StringVar(&cfg.BranchName, "branch-name", "bot-update-betterleaks", "Branch name prefix for the pull request")
	fs.DurationVar(&cfg.MinReleaseAge, "min-release-age", defaultMinReleaseAge, "Minimum age a GitHub release must reach before updating")
	fs.StringVar(&cfg.GitUserName, "git-user-name", "github-actions[bot]", "Git committer user name")
	fs.StringVar(&cfg.GitUserEmail, "git-user-email", "41898282+github-actions[bot]@users.noreply.github.com", "Git committer user email")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	validModes := map[string]bool{ModeAll: true, ModePlan: true, ModeApply: true}
	if !validModes[cfg.Mode] {
		return nil, fmt.Errorf("invalid mode: %q (must be all, plan, or apply)", cfg.Mode)
	}
	if (cfg.Mode == ModePlan || cfg.Mode == ModeApply) && strings.TrimSpace(cfg.PlanFile) == "" {
		return nil, fmt.Errorf("--plan-file is required when --mode=%s", cfg.Mode)
	}
	if cfg.MinReleaseAge < 0 {
		return nil, fmt.Errorf("invalid --min-release-age %v: must be non-negative", cfg.MinReleaseAge)
	}
	if err := validateBranchName(cfg.BranchName); err != nil {
		return nil, err
	}
	cfg.BranchName = strings.TrimSpace(cfg.BranchName)
	return cfg, nil
}

func validateBranchName(branch string) error {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return errors.New("branch-name must not be empty")
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("invalid branch-name %q: must not start with '-'", trimmed)
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return fmt.Errorf("invalid branch-name %q: must not contain whitespace", trimmed)
	}
	return nil
}

func gitEnv(cfg *Config) []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME="+cfg.GitUserName,
		"GIT_AUTHOR_EMAIL="+cfg.GitUserEmail,
		"GIT_COMMITTER_NAME="+cfg.GitUserName,
		"GIT_COMMITTER_EMAIL="+cfg.GitUserEmail,
	)
}

func resolveDefaultBranch(ctx context.Context, runner commandRunner, env []string, initialBranch string) string {
	if sym, err := runner.Output(ctx, env, "git", "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil && sym != "" {
		return strings.TrimPrefix(sym, "origin/")
	}
	if initialBranch != "" && initialBranch != "HEAD" {
		return initialBranch
	}
	if refName := strings.TrimSpace(os.Getenv("GITHUB_REF_NAME")); refName != "" {
		return refName
	}
	return "main"
}

func isValidCommitSHA(sha string) bool {
	if len(sha) != 40 {
		return false
	}
	for i := range len(sha) {
		c := sha[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isLowerHex6(s string) bool {
	if len(s) != 6 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func matchesManagedBranch(headRefName, baseBranch string) bool {
	if headRefName == baseBranch {
		return true
	}
	suffix, ok := strings.CutPrefix(headRefName, baseBranch+"-")
	return ok && isLowerHex6(suffix)
}

func defaultRandomHex6() (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// parseOnlyPackageChanged checks git status --porcelain output and ensures
// that only packageFilePath was modified.
func parseOnlyPackageChanged(porcelain string) (bool, error) {
	var paths []string
	for line := range strings.SplitSeq(porcelain, "\n") {
		if line == "" {
			continue
		}
		if len(line) < 4 {
			return false, fmt.Errorf("unexpected git status line: %q", line)
		}
		paths = append(paths, line[3:])
	}
	if len(paths) == 0 {
		return false, nil
	}
	for _, p := range paths {
		if p != packageFilePath {
			return false, fmt.Errorf("unexpected file changed by nix-update: %q (only %q is allowed)", p, packageFilePath)
		}
	}
	return true, nil
}

func buildMessages(oldVersion, newVersion string, meta workflowmeta.Metadata, isCI bool) (commitTitle, prTitle, prBody string, err error) {
	if !meta.IsComplete() && isCI {
		return "", "", "", fmt.Errorf("missing required workflow metadata in CI environment: %+v", meta)
	}
	if newVersion == "" {
		return "", "", "", errors.New("updated betterleaks version must not be empty")
	}

	if oldVersion != "" && oldVersion != newVersion {
		commitTitle = fmt.Sprintf("Update betterleaks from %s to %s", oldVersion, newVersion)
		prTitle = fmt.Sprintf("Update betterleaks to %s", newVersion)
	} else {
		commitTitle = fmt.Sprintf("Update betterleaks package hashes (%s)", newVersion)
		prTitle = commitTitle
	}

	parts := []string{
		meta.ProvenanceText("This PR was generated automatically"),
		fmt.Sprintf("- Package: `%s` (`%s` -> `%s`)\n- Release: https://github.com/betterleaks/betterleaks/releases/tag/v%s\n- Upstream nixpkgs PR: https://github.com/NixOS/nixpkgs/pull/603118",
			packageAttr, oldVersion, newVersion, newVersion),
	}
	return commitTitle, prTitle, strings.Join(parts, "\n\n"), nil
}

func writeGitHubOutput(key, value string) error {
	outputFile := os.Getenv("GITHUB_OUTPUT")
	if outputFile == "" {
		return nil
	}
	f, err := os.OpenFile(outputFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s=%s\n", key, value)
	return err
}

func writePlanFile(filePath string, plan *ExecutionPlan) error {
	if plan == nil {
		plan = &ExecutionPlan{}
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return fmt.Errorf("failed to marshal execution plan: %w", err)
	}
	if err := os.WriteFile(filePath, data, 0o600); err != nil {
		return fmt.Errorf("failed to write plan file %q: %w", filePath, err)
	}
	return nil
}

func readPlanFile(filePath string) (*ExecutionPlan, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read plan file %q: %w", filePath, err)
	}
	var plan ExecutionPlan
	if err := json.Unmarshal(data, &plan, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("failed to parse plan file %q: %w", filePath, err)
	}
	return &plan, nil
}

type githubRelease struct {
	TagName     string `json:"tag_name"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
}

type semver struct {
	major int
	minor int
	patch int
}

func parseStableSemver(raw string) (semver, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var nums [3]int
	for i, part := range parts {
		if part == "" || (len(part) > 1 && part[0] == '0') {
			return semver{}, false
		}
		for j := range len(part) {
			if part[j] < '0' || part[j] > '9' {
				return semver{}, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return semver{}, false
		}
		nums[i] = n
	}
	return semver{major: nums[0], minor: nums[1], patch: nums[2]}, true
}

func compareSemver(a, b semver) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	return 0
}

// selectTargetRelease picks the highest stable release strictly newer than currentVersion
// whose published_at timestamp is at least minAge old.
func selectTargetRelease(releases []githubRelease, currentVersion string, now time.Time, minAge time.Duration) (string, []string, error) {
	cur, ok := parseStableSemver(currentVersion)
	if !ok {
		return "", nil, fmt.Errorf("invalid current semver version %q", currentVersion)
	}

	var (
		hasBest       bool
		bestVer       semver
		bestRaw       string
		skippedRecent []string
	)
	for _, rel := range releases {
		if rel.Draft || rel.Prerelease {
			continue
		}
		rawVer, hasPrefix := strings.CutPrefix(rel.TagName, "v")
		if !hasPrefix {
			continue
		}
		cand, ok := parseStableSemver(rawVer)
		if !ok || compareSemver(cand, cur) <= 0 {
			continue
		}
		publishedAt, err := time.Parse(time.RFC3339, rel.PublishedAt)
		if err != nil {
			continue
		}
		if now.Sub(publishedAt) < minAge {
			skippedRecent = append(skippedRecent, rawVer)
			continue
		}
		if !hasBest || compareSemver(cand, bestVer) > 0 {
			hasBest = true
			bestVer = cand
			bestRaw = rawVer
		}
	}
	return bestRaw, skippedRecent, nil
}

func planUpdate(ctx context.Context, cfg *Config, runner commandRunner, checker leakcheck.Checker, nowFunc func() time.Time) (*ExecutionPlan, error) {
	env := gitEnv(cfg)

	initialBranch, _ := runner.Output(ctx, env, "git", "rev-parse", "--abbrev-ref", "HEAD")
	oldVersion, err := runner.Output(ctx, env, "nix", "eval", "--raw", ".#"+packageAttr+".version")
	if err != nil {
		return nil, fmt.Errorf("failed to read current %s version: %w", packageAttr, err)
	}
	oldVersion = strings.TrimSpace(oldVersion)
	if oldVersion == "" {
		return nil, fmt.Errorf("current %s version is empty", packageAttr)
	}

	releasesRaw, err := runner.Output(ctx, env, "gh", "api", "-X", "GET", upstreamReleasesPath)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch upstream releases for %s: %w", packageAttr, err)
	}
	var releases []githubRelease
	if err := json.Unmarshal([]byte(releasesRaw), &releases); err != nil {
		return nil, fmt.Errorf("failed to parse upstream releases for %s: %w", packageAttr, err)
	}

	targetVersion, skippedRecent, err := selectTargetRelease(releases, oldVersion, nowFunc(), cfg.MinReleaseAge)
	if err != nil {
		return nil, err
	}
	if len(skippedRecent) > 0 {
		fmt.Printf("Skipping release(s) younger than %v: %s\n", cfg.MinReleaseAge, strings.Join(skippedRecent, ", "))
	}
	if targetVersion == "" {
		fmt.Printf("No eligible updates for %s (%s).\n", packageAttr, oldVersion)
		return &ExecutionPlan{HasChanges: false}, nil
	}

	if err := runner.Run(ctx, env, "git", "switch", "-C", cfg.BranchName); err != nil {
		return nil, fmt.Errorf("failed to switch branch to %s: %w", cfg.BranchName, err)
	}

	if err := runner.Run(ctx, env, "nix-update", "--flake", "--version="+targetVersion, packageAttr); err != nil {
		return nil, fmt.Errorf("failed to run nix-update for %s %s: %w", packageAttr, targetVersion, err)
	}

	statusOut, err := runner.Output(ctx, env, "git", "-c", "core.quotePath=false", "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return nil, fmt.Errorf("failed to check git status: %w", err)
	}
	changed, err := parseOnlyPackageChanged(statusOut)
	if err != nil {
		return nil, err
	}
	if !changed {
		fmt.Printf("No updates for %s (%s).\n", packageAttr, oldVersion)
		return &ExecutionPlan{HasChanges: false}, nil
	}

	newVersion, err := runner.Output(ctx, env, "nix", "eval", "--raw", ".#"+packageAttr+".version")
	if err != nil {
		return nil, fmt.Errorf("failed to read updated %s version: %w", packageAttr, err)
	}
	newVersion = strings.TrimSpace(newVersion)
	if newVersion != targetVersion {
		return nil, fmt.Errorf("updated %s version %q does not match selected release %q", packageAttr, newVersion, targetVersion)
	}

	if err := runner.Run(ctx, env, "nix", "build", "--no-link", ".#"+packageAttr); err != nil {
		return nil, fmt.Errorf("failed to build updated %s (%s): %w", packageAttr, newVersion, err)
	}

	commitTitle, prTitle, prBody, err := buildMessages(oldVersion, newVersion, workflowmeta.Get(), os.Getenv("GITHUB_ACTIONS") == "true")
	if err != nil {
		return nil, err
	}

	if err := runner.Run(ctx, env, "git", "add", packageFilePath); err != nil {
		return nil, fmt.Errorf("failed to stage %s: %w", packageFilePath, err)
	}

	stagedDiff, err := runner.Output(ctx, env, "git", "diff", "--cached")
	if err != nil {
		return nil, fmt.Errorf("failed to get staged diff: %w", err)
	}
	if err := leakcheck.CheckMultiple(ctx, checker, commitTitle, prTitle, prBody, stagedDiff); err != nil {
		return nil, fmt.Errorf("pre-flight leak check failed for pull request payload: %w", err)
	}

	if err := runner.Run(ctx, env, "git", "commit", "--no-gpg-sign", "-m", commitTitle); err != nil {
		return nil, fmt.Errorf("failed to commit %s update: %w", packageAttr, err)
	}

	headCommit, err := runner.Output(ctx, env, "git", "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("failed to resolve HEAD commit: %w", err)
	}
	headCommit = strings.TrimSpace(headCommit)
	if !isValidCommitSHA(headCommit) {
		return nil, fmt.Errorf("invalid HEAD commit SHA %q", headCommit)
	}

	defaultBranch := resolveDefaultBranch(ctx, runner, env, initialBranch)
	return &ExecutionPlan{
		HasChanges:    true,
		DefaultBranch: defaultBranch,
		HeadCommit:    headCommit,
		OldVersion:    oldVersion,
		NewVersion:    newVersion,
		PRTitle:       prTitle,
		PRBody:        prBody,
	}, nil
}

type openPRRef struct {
	HeadRefName string `json:"headRefName"`
}

func resolvePRBranch(
	ctx context.Context,
	runner commandRunner,
	env []string,
	baseBranch string,
	randomSuffix func() (string, error),
) (branch string, hasOpenPR bool, err error) {
	raw, err := runner.Output(ctx, env, "gh", "pr", "list", "--author", "@me", "--state", "open", "--limit", "100", "--json", "headRefName")
	if err != nil {
		return "", false, fmt.Errorf("failed to list open PRs: %w", err)
	}
	var prs []openPRRef
	if err := json.Unmarshal([]byte(raw), &prs); err != nil {
		return "", false, fmt.Errorf("failed to parse open PR list: %w", err)
	}
	for _, pr := range prs {
		if matchesManagedBranch(pr.HeadRefName, baseBranch) {
			return pr.HeadRefName, true, nil
		}
	}
	suffix, err := randomSuffix()
	if err != nil {
		return "", false, fmt.Errorf("failed to generate branch suffix: %w", err)
	}
	return fmt.Sprintf("%s-%s", baseBranch, suffix), false, nil
}

func applyUpdate(ctx context.Context, cfg *Config, runner commandRunner, plan *ExecutionPlan, randomSuffix func() (string, error)) error {
	if plan == nil || !plan.HasChanges {
		fmt.Println("No planned changes to push or create.")
		return nil
	}
	if strings.TrimSpace(plan.DefaultBranch) == "" {
		return errors.New("planned defaultBranch must not be empty")
	}
	if !isValidCommitSHA(strings.TrimSpace(plan.HeadCommit)) {
		return fmt.Errorf("invalid planned headCommit %q", plan.HeadCommit)
	}
	if strings.TrimSpace(plan.PRTitle) == "" || strings.TrimSpace(plan.PRBody) == "" {
		return errors.New("planned prTitle and prBody must not be empty")
	}

	env := gitEnv(cfg)
	currentHead, err := runner.Output(ctx, env, "git", "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("failed to verify HEAD commit before push: %w", err)
	}
	if strings.TrimSpace(currentHead) != plan.HeadCommit {
		return fmt.Errorf("HEAD commit changed between plan (%s) and apply (%s)", plan.HeadCommit, strings.TrimSpace(currentHead))
	}

	targetBranch, hasOpenPR, err := resolvePRBranch(ctx, runner, env, cfg.BranchName, randomSuffix)
	if err != nil {
		return err
	}

	if err := runner.Run(ctx, env, "gh", "auth", "setup-git"); err != nil {
		return fmt.Errorf("failed to configure git authentication: %w", err)
	}
	fmt.Printf("Pushing to %s...\n", targetBranch)
	if err := runner.Run(ctx, env, "git", "push", "origin", plan.HeadCommit+":refs/heads/"+targetBranch, "--force"); err != nil {
		return fmt.Errorf("failed to push to %s: %w", targetBranch, err)
	}

	if !hasOpenPR {
		if err := runner.Run(ctx, env, "gh", "pr", "create",
			"--base", plan.DefaultBranch,
			"--head", targetBranch,
			"--title", plan.PRTitle,
			"--body", plan.PRBody,
		); err != nil {
			return fmt.Errorf("failed to create PR: %w", err)
		}
	} else {
		if err := runner.Run(ctx, env, "gh", "pr", "edit", targetBranch,
			"--title", plan.PRTitle,
			"--body", plan.PRBody,
		); err != nil {
			return fmt.Errorf("failed to update PR: %w", err)
		}
	}
	return nil
}
