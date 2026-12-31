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
	"path"
	"strconv"
	"strings"

	"github.com/kachick/workflows/internal/leakcheck"
	"github.com/kachick/workflows/internal/workflowmeta"
)

const (
	ModeAll   = "all"
	ModePlan  = "plan"
	ModeApply = "apply"
)

type Config struct {
	Mode              string
	PlanFile          string
	BranchName        string
	FlakeInputs       []string
	PostCommand       string
	PostCommitTitle   string
	WorkflowsFlakeRef string
	FailOnGoSumChange bool
	PRTitle           string
	PRBody            string
	GitUserName       string
	GitUserEmail      string
}

type ExecutionPlan struct {
	HasChanges         bool   `json:"hasChanges"`
	HasWorkflowChanges bool   `json:"hasWorkflowChanges,omitempty"`
	DefaultBranch      string `json:"defaultBranch,omitempty"`
	HeadCommit         string `json:"headCommit,omitempty"`
	CommitCount        int    `json:"commitCount,omitempty"`
	PRTitle            string `json:"prTitle,omitempty"`
	PRBody             string `json:"prBody,omitempty"`
	GoSumChanged       bool   `json:"goSumChanged,omitempty"`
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
	return strings.TrimSpace(stdout.String()), nil
}

func parseFlakeInputs(raw string) ([]string, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	for _, field := range fields {
		if strings.HasPrefix(field, "-") {
			return nil, fmt.Errorf("invalid flake input name %q: must not start with '-'", field)
		}
	}
	return fields, nil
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

func buildUpdateArgs(inputs []string) []string {
	args := []string{"flake", "update", "--commit-lock-file"}
	return append(args, inputs...)
}

func buildPRBody(customBody string, updates []flakeInputUpdate, meta workflowmeta.Metadata, isCI bool) (string, error) {
	if !meta.IsComplete() && isCI {
		return "", fmt.Errorf("missing required workflow metadata in CI environment: %+v", meta)
	}
	parts := []string{meta.ProvenanceText("This PR was generated automatically")}

	cleanCustom := strings.TrimSpace(customBody)
	if cleanCustom != "" && cleanCustom != "This PR was generated automatically." {
		parts = append(parts, cleanCustom)
	}

	if diffSection := formatFlakeLockUpdates(updates); diffSection != "" {
		parts = append(parts, diffSection)
	}

	return strings.Join(parts, "\n\n"), nil
}

func collectFlakeLockUpdates(ctx context.Context, runner commandRunner, env []string, defaultBranch string) []flakeInputUpdate {
	oldLock, err := runner.Output(ctx, env, "git", "show", fmt.Sprintf("origin/%s:flake.lock", defaultBranch))
	if err != nil {
		return nil
	}
	newLock, err := runner.Output(ctx, env, "git", "show", "HEAD:flake.lock")
	if err != nil {
		return nil
	}
	updates, err := diffFlakeLocks([]byte(oldLock), []byte(newLock))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to diff flake.lock for PR description: %v\n", err)
		return nil
	}
	return updates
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
		plan, err := planUpdate(ctx, cfg, runner, checker)
		if err != nil {
			return err
		}
		if err := writePlanFile(cfg.PlanFile, plan); err != nil {
			return err
		}
		if err := writeGitHubOutput("has_actions", strconv.FormatBool(plan.HasChanges)); err != nil {
			return fmt.Errorf("failed to write GITHUB_OUTPUT: %w", err)
		}
		if err := writeGitHubOutput("has_workflow_changes", strconv.FormatBool(plan.HasWorkflowChanges)); err != nil {
			return fmt.Errorf("failed to write GITHUB_OUTPUT: %w", err)
		}
		return nil
	}

	return execute(ctx, cfg, runner, checker)
}

func parseConfig(args []string) (*Config, error) {
	fs := flag.NewFlagSet("bump-flake-lock", flag.ContinueOnError)

	cfg := &Config{}
	var flakeInputsRaw string
	fs.StringVar(&cfg.Mode, "mode", ModeAll, "Execution mode (all, plan, or apply)")
	fs.StringVar(&cfg.PlanFile, "plan-file", "", "Path to JSON plan file for plan/apply modes")
	fs.StringVar(&cfg.BranchName, "branch-name", "bot-update-flake-lock", "Branch name to push changes to")
	fs.StringVar(&flakeInputsRaw, "flake-inputs", "", "Space- or comma-separated flake inputs to update (empty updates all)")
	fs.StringVar(&cfg.PostCommand, "post-command", "", "Command to run after updating flake.lock")
	fs.StringVar(&cfg.PostCommitTitle, "post-commit-title", "", "Commit message for post-command changes")
	fs.StringVar(&cfg.WorkflowsFlakeRef, "workflows-flake-ref", "", "Flake ref matching the running workflow revision (exported as WORKFLOWS_FLAKE_REF to post-command)")
	fs.BoolVar(&cfg.FailOnGoSumChange, "fail-on-go-sum-change", false, "Commit and push go.sum changes from post-command, then exit with an error")
	fs.StringVar(&cfg.PRTitle, "pr-title", "Bump flake.lock and related dependencies", "Title for the pull request")
	fs.StringVar(&cfg.PRBody, "pr-body", "", "Additional body for the pull request")
	fs.StringVar(&cfg.GitUserName, "git-user-name", "github-actions[bot]", "Git committer user name")
	fs.StringVar(&cfg.GitUserEmail, "git-user-email", "41898282+github-actions[bot]@users.noreply.github.com", "Git committer user email")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	// Environment variable fallbacks for GitHub Actions (only when not explicitly set via CLI flags).
	if !explicit["branch-name"] {
		if env := os.Getenv("PR_BRANCH"); env != "" {
			cfg.BranchName = env
		}
	}
	if !explicit["flake-inputs"] {
		if env := os.Getenv("FLAKE_INPUTS"); env != "" {
			flakeInputsRaw = env
		}
	}
	if !explicit["post-command"] {
		if env := os.Getenv("POST_COMMAND"); env != "" {
			cfg.PostCommand = env
		}
	}
	if !explicit["post-commit-title"] {
		if env := os.Getenv("POST_COMMIT_TITLE"); env != "" {
			cfg.PostCommitTitle = env
		}
	}
	if !explicit["workflows-flake-ref"] {
		if env := os.Getenv("WORKFLOWS_FLAKE_REF"); env != "" {
			cfg.WorkflowsFlakeRef = env
		}
	}
	if !explicit["fail-on-go-sum-change"] {
		if env := strings.TrimSpace(os.Getenv("FAIL_ON_GO_SUM_CHANGE")); env != "" {
			val, err := strconv.ParseBool(env)
			if err != nil {
				return nil, fmt.Errorf("invalid FAIL_ON_GO_SUM_CHANGE %q: %w", env, err)
			}
			cfg.FailOnGoSumChange = val
		}
	}
	if !explicit["pr-title"] {
		if env := os.Getenv("PR_TITLE"); env != "" {
			cfg.PRTitle = env
		}
	}
	if !explicit["pr-body"] {
		if env := os.Getenv("PR_BODY"); env != "" {
			cfg.PRBody = env
		}
	}

	validModes := map[string]bool{ModeAll: true, ModePlan: true, ModeApply: true}
	if !validModes[cfg.Mode] {
		return nil, fmt.Errorf("invalid mode: %q (must be all, plan, or apply)", cfg.Mode)
	}
	if (cfg.Mode == ModePlan || cfg.Mode == ModeApply) && strings.TrimSpace(cfg.PlanFile) == "" {
		return nil, fmt.Errorf("--plan-file is required when --mode=%s", cfg.Mode)
	}

	cfg.BranchName = strings.TrimSpace(cfg.BranchName)
	if err := validateBranchName(cfg.BranchName); err != nil {
		return nil, err
	}

	flakeInputs, err := parseFlakeInputs(flakeInputsRaw)
	if err != nil {
		return nil, err
	}
	cfg.FlakeInputs = flakeInputs

	return cfg, nil
}

func gitEnv(cfg *Config) []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME="+cfg.GitUserName,
		"GIT_AUTHOR_EMAIL="+cfg.GitUserEmail,
		"GIT_COMMITTER_NAME="+cfg.GitUserName,
		"GIT_COMMITTER_EMAIL="+cfg.GitUserEmail,
	)
}

func filterEnv(env []string, droppedPrefixes ...string) []string {
	var filtered []string
	for _, e := range env {
		dropped := false
		for _, prefix := range droppedPrefixes {
			if strings.HasPrefix(e, prefix) {
				dropped = true
				break
			}
		}
		if !dropped {
			filtered = append(filtered, e)
		}
	}
	return filtered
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

func appendFile(filePath string, content string) error {
	f, err := os.OpenFile(filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(content)
	return err
}

func writeGitHubOutput(key, value string) error {
	outputFile := os.Getenv("GITHUB_OUTPUT")
	if outputFile == "" {
		return nil
	}
	return appendFile(outputFile, fmt.Sprintf("%s=%s\n", key, value))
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

func execute(ctx context.Context, cfg *Config, runner commandRunner, checker leakcheck.Checker) error {
	return executeWithSuffix(ctx, cfg, runner, checker, defaultRandomHex6)
}

func hasGoSumChange(namesOutput string) bool {
	for line := range strings.SplitSeq(namesOutput, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && path.Base(trimmed) == "go.sum" {
			return true
		}
	}
	return false
}

func hasWorkflowFileChanges(namesOutput string) bool {
	for line := range strings.SplitSeq(namesOutput, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		cleaned := path.Clean(trimmed)
		if strings.HasPrefix(cleaned, ".github/workflows/") {
			return true
		}
	}
	return false
}

func planUpdate(ctx context.Context, cfg *Config, runner commandRunner, checker leakcheck.Checker) (*ExecutionPlan, error) {
	env := gitEnv(cfg)

	// Capture checked-out branch before switching so repositories with non-"main" default branches
	// still resolve the base branch when actions/checkout leaves refs/remotes/origin/HEAD unset.
	initialBranch, _ := runner.Output(ctx, env, "git", "rev-parse", "--abbrev-ref", "HEAD")

	if err := runner.Run(ctx, env, "git", "switch", "-C", cfg.BranchName); err != nil {
		return nil, fmt.Errorf("failed to switch branch to %s: %w", cfg.BranchName, err)
	}

	if err := runner.Run(ctx, env, "nix", buildUpdateArgs(cfg.FlakeInputs)...); err != nil {
		return nil, fmt.Errorf("failed to update flake.lock: %w", err)
	}

	goSumChanged := false
	if cfg.PostCommand != "" {
		// Avoid passing powerful GitHub tokens to external post-update commands (defense in depth for --mode=all).
		postEnv := filterEnv(env, "GITHUB_TOKEN=", "GH_TOKEN=", "WORKFLOWS_FLAKE_REF=")
		if cfg.WorkflowsFlakeRef != "" {
			postEnv = append(postEnv, "WORKFLOWS_FLAKE_REF="+cfg.WorkflowsFlakeRef)
		}
		if err := runner.Run(ctx, postEnv, "sh", "-c", cfg.PostCommand); err != nil {
			return nil, fmt.Errorf("failed to run post-command: %w", err)
		}

		status, err := runner.Output(ctx, env, "git", "status", "--porcelain")
		if err != nil {
			return nil, fmt.Errorf("failed to check git status: %w", err)
		}
		if status != "" {
			title := cfg.PostCommitTitle
			if title == "" {
				title = cfg.PostCommand
			}
			if err := checker.Check(ctx, title); err != nil {
				return nil, fmt.Errorf("pre-flight leak check failed for post-command commit message: %w", err)
			}
			if err := runner.Run(ctx, env, "git", "add", "-A"); err != nil {
				return nil, fmt.Errorf("failed to stage post-command changes: %w", err)
			}
			stagedDiff, err := runner.Output(ctx, env, "git", "diff", "--cached")
			if err != nil {
				return nil, fmt.Errorf("failed to get staged diff for post-command changes: %w", err)
			}
			if err := checker.Check(ctx, stagedDiff); err != nil {
				return nil, fmt.Errorf("pre-flight leak check failed for post-command staged diff: %w", err)
			}
			if cfg.FailOnGoSumChange {
				changedNames, err := runner.Output(ctx, env, "git", "diff", "--cached", "--name-only")
				if err != nil {
					return nil, fmt.Errorf("failed to list staged files for post-command changes: %w", err)
				}
				goSumChanged = hasGoSumChange(changedNames)
			}
			if err := runner.Run(ctx, env, "git", "commit", "--no-gpg-sign", "-m", title); err != nil {
				return nil, fmt.Errorf("failed to commit post-command changes: %w", err)
			}
		}
	}

	defaultBranch := resolveDefaultBranch(ctx, runner, env, initialBranch)

	countStr, err := runner.Output(ctx, env, "git", "rev-list", "--count", fmt.Sprintf("origin/%s..", defaultBranch))
	if err != nil {
		return nil, fmt.Errorf("failed to count commits ahead of origin/%s: %w", defaultBranch, err)
	}
	count, err := strconv.Atoi(countStr)
	if err != nil {
		return nil, fmt.Errorf("invalid commit count %q: %w", countStr, err)
	}

	var updates []flakeInputUpdate
	if count > 0 {
		updates = collectFlakeLockUpdates(ctx, runner, env, defaultBranch)
	}

	body, err := buildPRBody(cfg.PRBody, updates, workflowmeta.Get(), os.Getenv("GITHUB_ACTIONS") == "true")
	if err != nil {
		return nil, fmt.Errorf("failed to build PR body: %w", err)
	}

	if count <= 0 {
		fmt.Println("No commits added. Nothing to push or create.")
		return &ExecutionPlan{HasChanges: false}, nil
	}

	outgoingDiff, err := runner.Output(ctx, env, "git", "diff", fmt.Sprintf("origin/%s..", defaultBranch))
	if err != nil {
		return nil, fmt.Errorf("failed to get outgoing diff: %w", err)
	}
	outgoingLog, err := runner.Output(ctx, env, "git", "log", "--format=%B", fmt.Sprintf("origin/%s..", defaultBranch))
	if err != nil {
		return nil, fmt.Errorf("failed to get outgoing commit messages: %w", err)
	}

	if err := leakcheck.CheckMultiple(ctx, checker, cfg.PRTitle, body, outgoingLog, outgoingDiff); err != nil {
		return nil, fmt.Errorf("pre-flight leak check failed for pull request payload: %w", err)
	}

	headCommit, err := runner.Output(ctx, env, "git", "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("failed to resolve HEAD commit: %w", err)
	}
	headCommit = strings.TrimSpace(headCommit)
	if !isValidCommitSHA(headCommit) {
		return nil, fmt.Errorf("invalid HEAD commit SHA %q", headCommit)
	}

	// Disable path quoting and rename collapsing so every added, modified, or deleted path
	// under .github/workflows/ is listed verbatim.
	changedFiles, err := runner.Output(ctx, env, "git", "-c", "core.quotePath=false", "diff", "--no-renames", "--name-only", fmt.Sprintf("origin/%s..", defaultBranch))
	if err != nil {
		return nil, fmt.Errorf("failed to list outgoing changed files: %w", err)
	}

	return &ExecutionPlan{
		HasChanges:         true,
		HasWorkflowChanges: hasWorkflowFileChanges(changedFiles),
		DefaultBranch:      defaultBranch,
		HeadCommit:         headCommit,
		CommitCount:        count,
		PRTitle:            cfg.PRTitle,
		PRBody:             body,
		GoSumChanged:       goSumChanged,
	}, nil
}

func applyUpdate(ctx context.Context, cfg *Config, runner commandRunner, plan *ExecutionPlan, randomSuffix func() (string, error)) error {
	if plan == nil || !plan.HasChanges || plan.CommitCount <= 0 {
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

	fmt.Printf("Found %d commit(s).\n", plan.CommitCount)
	// Configure git credentials only after post-command and leak checks finish,
	// so untrusted code in post-command cannot read tokens from .git/config.
	if err := runner.Run(ctx, env, "gh", "auth", "setup-git"); err != nil {
		return fmt.Errorf("failed to configure git authentication: %w", err)
	}
	fmt.Printf("Pushing to %s...\n", targetBranch)
	if err := runner.Run(ctx, env, "git", "push", "origin", plan.HeadCommit+":refs/heads/"+targetBranch, "--force"); err != nil {
		return fmt.Errorf("failed to push to %s: %w", targetBranch, err)
	}

	if !hasOpenPR {
		createArgs := []string{
			"pr", "create",
			"--base", plan.DefaultBranch,
			"--head", targetBranch,
			"--title", plan.PRTitle,
			"--body", plan.PRBody,
		}
		if err := runner.Run(ctx, env, "gh", createArgs...); err != nil {
			return fmt.Errorf("failed to create PR: %w", err)
		}
	} else {
		editArgs := []string{
			"pr", "edit", targetBranch,
			"--body", plan.PRBody,
		}
		if err := runner.Run(ctx, env, "gh", editArgs...); err != nil {
			return fmt.Errorf("failed to update PR description: %w", err)
		}
	}

	if plan.GoSumChanged {
		return errors.New("go.sum changed during post-command; review the pull request before merging")
	}

	return nil
}

func executeWithSuffix(ctx context.Context, cfg *Config, runner commandRunner, checker leakcheck.Checker, randomSuffix func() (string, error)) error {
	plan, err := planUpdate(ctx, cfg, runner, checker)
	if err != nil {
		return err
	}
	return applyUpdate(ctx, cfg, runner, plan, randomSuffix)
}
