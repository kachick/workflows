package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kachick/workflows/internal/leakcheck"
	"github.com/kachick/workflows/internal/workflowmeta"
)

func TestFilterEnv(t *testing.T) {
	env := []string{
		"PATH=/usr/bin",
		"GITHUB_TOKEN=secret-token",
		"GH_TOKEN=another-secret",
		"USER=runner",
	}

	got := filterEnv(env, "GITHUB_TOKEN=", "GH_TOKEN=")
	expected := []string{"PATH=/usr/bin", "USER=runner"}

	if !slices.Equal(got, expected) {
		t.Errorf("filterEnv() = %v, want %v", got, expected)
	}
}

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := parseConfig([]string{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.BranchName != "bot-update-flake-lock" {
		t.Errorf("expected default branch-name 'bot-update-flake-lock', got %q", cfg.BranchName)
	}
	if cfg.PRTitle != "Bump flake.lock and related dependencies" {
		t.Errorf("expected default pr-title, got %q", cfg.PRTitle)
	}
	if cfg.PRBody != "" {
		t.Errorf("expected default pr-body '', got %q", cfg.PRBody)
	}
	if len(cfg.FlakeInputs) != 0 {
		t.Errorf("expected default flake-inputs to be empty, got %v", cfg.FlakeInputs)
	}
}

func TestParseConfigFlags(t *testing.T) {
	args := []string{
		"--branch-name=custom-branch",
		"--flake-inputs=nixpkgs, home-manager",
		"--post-command=echo update",
		"--post-commit-title=custom title",
		"--pr-title=Custom PR",
		"--pr-body=Custom body",
	}

	cfg, err := parseConfig(args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.BranchName != "custom-branch" {
		t.Errorf("expected 'custom-branch', got %q", cfg.BranchName)
	}
	if !slices.Equal(cfg.FlakeInputs, []string{"nixpkgs", "home-manager"}) {
		t.Errorf("expected [nixpkgs home-manager], got %v", cfg.FlakeInputs)
	}
	if cfg.PostCommand != "echo update" {
		t.Errorf("expected 'echo update', got %q", cfg.PostCommand)
	}
	if cfg.PostCommitTitle != "custom title" {
		t.Errorf("expected 'custom title', got %q", cfg.PostCommitTitle)
	}
	if cfg.PRTitle != "Custom PR" {
		t.Errorf("expected 'Custom PR', got %q", cfg.PRTitle)
	}
	if cfg.PRBody != "Custom body" {
		t.Errorf("expected 'Custom body', got %q", cfg.PRBody)
	}
}

func TestParseConfigEnvFallback(t *testing.T) {
	t.Setenv("PR_BRANCH", "env-branch")
	t.Setenv("FLAKE_INPUTS", "nixpkgs")
	t.Setenv("POST_COMMAND", "env-command")
	t.Setenv("PR_BODY", "env-body")

	cfg, err := parseConfig([]string{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.BranchName != "env-branch" {
		t.Errorf("expected branch from env, got %q", cfg.BranchName)
	}
	if !slices.Equal(cfg.FlakeInputs, []string{"nixpkgs"}) {
		t.Errorf("expected flake-inputs from env, got %v", cfg.FlakeInputs)
	}
	if cfg.PostCommand != "env-command" {
		t.Errorf("expected post-command from env, got %q", cfg.PostCommand)
	}
	if cfg.PRBody != "env-body" {
		t.Errorf("expected pr-body from env, got %q", cfg.PRBody)
	}
}

func TestParseConfigFlagPrecedenceAndValidation(t *testing.T) {
	t.Run("explicit default CLI flag overrides env var", func(t *testing.T) {
		t.Setenv("PR_BRANCH", "env-branch")
		t.Setenv("PR_TITLE", "env-title")

		cfg, err := parseConfig([]string{
			"--branch-name=bot-update-flake-lock",
			"--pr-title=Bump flake.lock and related dependencies",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.BranchName != "bot-update-flake-lock" {
			t.Errorf("expected CLI branch-name, got %q", cfg.BranchName)
		}
		if cfg.PRTitle != "Bump flake.lock and related dependencies" {
			t.Errorf("expected CLI pr-title, got %q", cfg.PRTitle)
		}
	})

	t.Run("rejects branch name starting with dash", func(t *testing.T) {
		if _, err := parseConfig([]string{"--branch-name=-bad"}); err == nil {
			t.Fatal("expected error for branch-name starting with '-', got nil")
		}
	})

	t.Run("mode and plan-file validation", func(t *testing.T) {
		cfg, err := parseConfig([]string{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Mode != ModeAll {
			t.Errorf("expected default mode %q, got %q", ModeAll, cfg.Mode)
		}

		for _, mode := range []string{ModePlan, ModeApply} {
			if _, err := parseConfig([]string{"--mode=" + mode}); err == nil {
				t.Errorf("expected error for mode %s without --plan-file, got nil", mode)
			}
			cfg, err := parseConfig([]string{"--mode=" + mode, "--plan-file=/tmp/plan.json"})
			if err != nil {
				t.Fatalf("mode %s with plan-file: unexpected error: %v", mode, err)
			}
			if cfg.Mode != mode || cfg.PlanFile != "/tmp/plan.json" {
				t.Errorf("got mode=%q plan-file=%q", cfg.Mode, cfg.PlanFile)
			}
		}

		if _, err := parseConfig([]string{"--mode=invalid"}); err == nil {
			t.Error("expected error for invalid mode, got nil")
		}
	})
}

type fakeBumpRunner struct {
	outputs map[string]string
	runErrs map[string]error
	calls   []string
}

func (f *fakeBumpRunner) Run(_ context.Context, _ []string, name string, args ...string) error {
	key := fmt.Sprintf("%s %s", name, strings.Join(args, " "))
	f.calls = append(f.calls, key)
	if err, ok := f.runErrs[key]; ok {
		return err
	}
	return nil
}

func (f *fakeBumpRunner) Output(_ context.Context, _ []string, name string, args ...string) (string, error) {
	key := fmt.Sprintf("%s %s", name, strings.Join(args, " "))
	f.calls = append(f.calls, key)
	if out, ok := f.outputs[key]; ok {
		return out, nil
	}
	return "", fmt.Errorf("no fake output for %q", key)
}

type fakeLeakChecker struct {
	err error
}

func (f fakeLeakChecker) Check(_ context.Context, _ string) error {
	return f.err
}

func TestExecuteWorkflows(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "false")

	t.Run("stops early when no commits were added and uses initial branch fallback", func(t *testing.T) {
		runner := &fakeBumpRunner{
			outputs: map[string]string{
				"git rev-parse --abbrev-ref HEAD":      "master",
				"git rev-list --count origin/master..": "0",
			},
		}
		cfg := &Config{BranchName: "bot-update-flake-lock", PRTitle: "Bump"}
		if err := execute(context.Background(), cfg, runner, fakeLeakChecker{}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, c := range runner.calls {
			if strings.HasPrefix(c, "git push") || strings.HasPrefix(c, "gh ") {
				t.Errorf("should not push or invoke gh when count == 0, saw %q", c)
			}
		}
	})

	t.Run("aborts before push when leakcheck fails", func(t *testing.T) {
		runner := &fakeBumpRunner{
			outputs: map[string]string{
				"git rev-parse --abbrev-ref HEAD":    "main",
				"git rev-list --count origin/main..": "1",
				"git diff origin/main..":             "diff content",
				"git log --format=%B origin/main..":  "commit msg",
			},
		}
		cfg := &Config{BranchName: "bot-update-flake-lock", PRTitle: "Bump"}
		err := execute(context.Background(), cfg, runner, fakeLeakChecker{err: leakcheck.ErrLeakDetected})
		if !errors.Is(err, leakcheck.ErrLeakDetected) {
			t.Fatalf("expected ErrLeakDetected, got %v", err)
		}
		for _, c := range runner.calls {
			if strings.HasPrefix(c, "git push") || strings.HasPrefix(c, "gh ") {
				t.Errorf("must not push or call gh after leak check failure, saw %q", c)
			}
		}
	})

	t.Run("creates suffixed PR when none is open and reuses matching open PR branch", func(t *testing.T) {
		const (
			listCmd  = "gh pr list --author @me --state open --limit 100 --json headRefName"
			headSHA  = "0123456789abcdef0123456789abcdef01234567"
			namesCmd = "git -c core.quotePath=false diff --no-renames --name-only origin/main.."
		)
		fixedSuffix := func() (string, error) { return "a1b2c3", nil }

		for _, tc := range []struct {
			name       string
			openPRJSON string
			wantPush   string
			wantPRCall string
		}{
			{
				name:       "create new suffixed PR when no open PR exists",
				openPRJSON: `[]`,
				wantPush:   "git push origin " + headSHA + ":refs/heads/bot-update-flake-lock-a1b2c3 --force",
				wantPRCall: "gh pr create --base main --head bot-update-flake-lock-a1b2c3",
			},
			{
				name:       "ignore unrelated branch sharing prefix and create new suffixed PR",
				openPRJSON: `[{"headRefName":"bot-update-flake-lock-extra"}]`,
				wantPush:   "git push origin " + headSHA + ":refs/heads/bot-update-flake-lock-a1b2c3 --force",
				wantPRCall: "gh pr create --base main --head bot-update-flake-lock-a1b2c3",
			},
			{
				name:       "reuse legacy fixed branch name when open",
				openPRJSON: `[{"headRefName":"bot-update-flake-lock"}]`,
				wantPush:   "git push origin " + headSHA + ":refs/heads/bot-update-flake-lock --force",
				wantPRCall: "gh pr edit bot-update-flake-lock --body",
			},
			{
				name:       "reuse existing suffixed open PR branch",
				openPRJSON: `[{"headRefName":"bot-update-flake-lock-dead01"}]`,
				wantPush:   "git push origin " + headSHA + ":refs/heads/bot-update-flake-lock-dead01 --force",
				wantPRCall: "gh pr edit bot-update-flake-lock-dead01 --body",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runner := &fakeBumpRunner{
					outputs: map[string]string{
						"git rev-parse --abbrev-ref HEAD":    "main",
						"git rev-list --count origin/main..": "1",
						"git diff origin/main..":             "diff",
						"git log --format=%B origin/main..":  "msg",
						"git rev-parse HEAD":                 headSHA,
						namesCmd:                             "flake.lock\n",
						listCmd:                              tc.openPRJSON,
					},
				}
				cfg := &Config{BranchName: "bot-update-flake-lock", PRTitle: "Bump"}
				if err := executeWithSuffix(context.Background(), cfg, runner, fakeLeakChecker{}, fixedSuffix); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				var foundPush, foundPR bool
				for _, c := range runner.calls {
					if c == tc.wantPush {
						foundPush = true
					}
					if strings.HasPrefix(c, tc.wantPRCall) {
						foundPR = true
					}
				}
				if !foundPush {
					t.Errorf("expected push call %q, got calls: %v", tc.wantPush, runner.calls)
				}
				if !foundPR {
					t.Errorf("expected PR call starting with %q, got calls: %v", tc.wantPRCall, runner.calls)
				}
			})
		}
	})

	t.Run("fails closed before push when listing open PRs fails", func(t *testing.T) {
		const headSHA = "0123456789abcdef0123456789abcdef01234567"
		runner := &fakeBumpRunner{
			outputs: map[string]string{
				"git rev-parse --abbrev-ref HEAD":    "main",
				"git rev-list --count origin/main..": "1",
				"git diff origin/main..":             "diff",
				"git log --format=%B origin/main..":  "msg",
				"git rev-parse HEAD":                 headSHA,
				"git -c core.quotePath=false diff --no-renames --name-only origin/main..": "flake.lock\n",
			},
		}
		cfg := &Config{BranchName: "bot-update-flake-lock", PRTitle: "Bump"}
		if err := execute(context.Background(), cfg, runner, fakeLeakChecker{}); err == nil {
			t.Fatal("expected error when gh pr list fails, got nil")
		}
		for _, c := range runner.calls {
			if strings.HasPrefix(c, "git push") || strings.HasPrefix(c, "gh pr create") {
				t.Errorf("must not push or create PR when open PR lookup fails, saw %q", c)
			}
		}
	})

	t.Run("commits pushes and opens PR before failing on go.sum change", func(t *testing.T) {
		const headSHA = "0123456789abcdef0123456789abcdef01234567"
		runner := &fakeBumpRunner{
			outputs: map[string]string{
				"git rev-parse --abbrev-ref HEAD":    "main",
				"git status --porcelain":             " M pkgs/resume/go.sum",
				"git diff --cached":                  "diff --git a/pkgs/resume/go.sum b/pkgs/resume/go.sum",
				"git diff --cached --name-only":      "pkgs/resume/go.mod\npkgs/resume/go.sum\n",
				"git rev-list --count origin/main..": "1",
				"git diff origin/main..":             "diff",
				"git log --format=%B origin/main..":  "msg",
				"git rev-parse HEAD":                 headSHA,
				"git -c core.quotePath=false diff --no-renames --name-only origin/main..": "flake.lock\npkgs/resume/go.sum\n",
				"gh pr list --author @me --state open --limit 100 --json headRefName":     `[]`,
			},
		}
		cfg := &Config{
			BranchName:        "bot-update-flake-lock",
			PostCommand:       "sync-go",
			PostCommitTitle:   "Sync Go version",
			WorkflowsFlakeRef: "github:kachick/workflows/deadbeef",
			FailOnGoSumChange: true,
			PRTitle:           "Bump",
		}
		err := executeWithSuffix(context.Background(), cfg, runner, fakeLeakChecker{}, func() (string, error) {
			return "a1b2c3", nil
		})
		if err == nil || !strings.Contains(err.Error(), "go.sum") {
			t.Fatalf("expected go.sum error after PR creation, got %v", err)
		}
		var pushed, created bool
		for _, c := range runner.calls {
			if strings.HasPrefix(c, "git push") {
				pushed = true
			}
			if strings.HasPrefix(c, "gh pr create") {
				created = true
			}
		}
		if !pushed || !created {
			t.Errorf("expected push (%v) and PR create (%v) before returning error; calls: %v", pushed, created, runner.calls)
		}
	})
}

func TestPlanAndApplyTwoPhase(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "false")
	const headSHA = "abcdef0123456789abcdef0123456789abcdef01"

	t.Run("plan performs no network writes and apply pushes verified commit", func(t *testing.T) {
		tmpDir := t.TempDir()
		planFile := filepath.Join(tmpDir, "bump-plan.json")

		planRunner := &fakeBumpRunner{
			outputs: map[string]string{
				"git rev-parse --abbrev-ref HEAD":    "main",
				"git status --porcelain":             " M .github/workflows/ci.yml\n M go.sum",
				"git diff --cached":                  "diff",
				"git diff --cached --name-only":      ".github/workflows/ci.yml\ngo.sum\n",
				"git rev-list --count origin/main..": "2",
				"git diff origin/main..":             "diff",
				"git log --format=%B origin/main..":  "msg",
				"git rev-parse HEAD":                 headSHA,
				"git -c core.quotePath=false diff --no-renames --name-only origin/main..": "flake.lock\n.github/workflows/ci.yml\ngo.sum\n",
			},
		}
		planCfg := &Config{
			Mode:              ModePlan,
			PlanFile:          planFile,
			BranchName:        "bot-update-flake-lock",
			PostCommand:       "task selfup",
			PostCommitTitle:   "Sync CI",
			FailOnGoSumChange: true,
			PRTitle:           "Bump",
		}

		plan, err := planUpdate(context.Background(), planCfg, planRunner, fakeLeakChecker{})
		if err != nil {
			t.Fatalf("planUpdate failed: %v", err)
		}
		for _, c := range planRunner.calls {
			if strings.HasPrefix(c, "git push") || strings.HasPrefix(c, "gh ") {
				t.Errorf("planUpdate must not invoke push or gh, saw %q", c)
			}
		}
		if !plan.HasChanges || !plan.HasWorkflowChanges || !plan.GoSumChanged || plan.HeadCommit != headSHA || plan.DefaultBranch != "main" {
			t.Fatalf("unexpected plan: %+v", plan)
		}

		if err := writePlanFile(planFile, plan); err != nil {
			t.Fatalf("writePlanFile failed: %v", err)
		}
		loaded, err := readPlanFile(planFile)
		if err != nil {
			t.Fatalf("readPlanFile failed: %v", err)
		}

		applyRunner := &fakeBumpRunner{
			outputs: map[string]string{
				"git rev-parse HEAD": headSHA,
				"gh pr list --author @me --state open --limit 100 --json headRefName": `[]`,
			},
		}
		applyCfg := &Config{
			Mode:       ModeApply,
			PlanFile:   planFile,
			BranchName: "bot-update-flake-lock",
		}
		err = applyUpdate(context.Background(), applyCfg, applyRunner, loaded, func() (string, error) {
			return "a1b2c3", nil
		})
		if err == nil || !strings.Contains(err.Error(), "go.sum") {
			t.Fatalf("expected go.sum error after PR creation, got %v", err)
		}

		wantPush := "git push origin " + headSHA + ":refs/heads/bot-update-flake-lock-a1b2c3 --force"
		var foundPush, foundCreate bool
		for _, c := range applyRunner.calls {
			if c == wantPush {
				foundPush = true
			}
			if strings.HasPrefix(c, "gh pr create --base main --head bot-update-flake-lock-a1b2c3 --title Bump") {
				foundCreate = true
			}
		}
		if !foundPush || !foundCreate {
			t.Errorf("expected push (%v) and create (%v), got calls: %v", foundPush, foundCreate, applyRunner.calls)
		}
	})

	t.Run("apply fails closed when HEAD commit changed since plan", func(t *testing.T) {
		applyRunner := &fakeBumpRunner{
			outputs: map[string]string{
				"git rev-parse HEAD": "ffffffffffffffffffffffffffffffffffffffff",
			},
		}
		plan := &ExecutionPlan{
			HasChanges:    true,
			DefaultBranch: "main",
			HeadCommit:    headSHA,
			CommitCount:   1,
			PRTitle:       "Bump",
			PRBody:        "Body",
		}
		cfg := &Config{Mode: ModeApply, BranchName: "bot-update-flake-lock"}
		if err := applyUpdate(context.Background(), cfg, applyRunner, plan, defaultRandomHex6); err == nil {
			t.Fatal("expected error when HEAD commit changed between plan and apply, got nil")
		}
		for _, c := range applyRunner.calls {
			if strings.HasPrefix(c, "git push") || strings.HasPrefix(c, "gh ") {
				t.Errorf("must not push or call gh on HEAD mismatch, saw %q", c)
			}
		}
	})

	t.Run("readPlanFile rejects unknown JSON fields", func(t *testing.T) {
		tmpDir := t.TempDir()
		badPlan := filepath.Join(tmpDir, "bad-plan.json")
		if err := os.WriteFile(badPlan, []byte(`{"hasChanges":true,"unexpected":1}`), 0o600); err != nil {
			t.Fatalf("failed to write bad plan: %v", err)
		}
		if _, err := readPlanFile(badPlan); err == nil {
			t.Fatal("expected error for unknown JSON field, got nil")
		}
	})
}

func TestHasWorkflowFileChanges(t *testing.T) {
	if !hasWorkflowFileChanges("flake.lock\n.github/workflows/ci.yml\n") {
		t.Error("expected true when .github/workflows/ file changed")
	}
	if hasWorkflowFileChanges("flake.lock\n.github/renovate.jsonc\n.github/workflows-backup/ci.yml\n") {
		t.Error("expected false when no .github/workflows/ file changed")
	}
}

func TestHasGoSumChange(t *testing.T) {
	if !hasGoSumChange("go.mod\npkgs/resume/go.sum\n") {
		t.Error("expected true for nested go.sum")
	}
	if hasGoSumChange("go.mod\ngo.work\npkgs/resume/go.sum.bak\n") {
		t.Error("expected false when no go.sum file changed")
	}
}

func TestParseFlakeInputs(t *testing.T) {
	t.Run("rejects option-like input names", func(t *testing.T) {
		if _, err := parseFlakeInputs("nixpkgs --override-input"); err == nil {
			t.Fatal("expected error for input starting with '-', got nil")
		}
	})

	t.Run("builds nix flake update arguments", func(t *testing.T) {
		allArgs := buildUpdateArgs(nil)
		if !slices.Equal(allArgs, []string{"flake", "update", "--commit-lock-file"}) {
			t.Errorf("unexpected args for full update: %v", allArgs)
		}

		subsetArgs := buildUpdateArgs([]string{"nixpkgs", "home-manager"})
		if !slices.Equal(subsetArgs, []string{"flake", "update", "--commit-lock-file", "nixpkgs", "home-manager"}) {
			t.Errorf("unexpected args for subset update: %v", subsetArgs)
		}
	})
}

func TestBuildPRBody(t *testing.T) {
	completeMeta := workflowmeta.Metadata{
		ServerURL:          "https://github.com",
		Repository:         "kachick/workflows",
		RunID:              "12345678",
		WorkflowRepository: "kachick/workflows",
		WorkflowSHA:        "c4c03dd9c5377b99ca53183897baaf53114b86db",
		WorkflowFilePath:   ".github/workflows/reusable-bump-flake-lock.yml",
	}

	expectedHeader := "This PR was generated automatically by [actions/runs/12345678](https://github.com/kachick/workflows/actions/runs/12345678) (defined at [kachick/workflows@c4c03dd](https://github.com/kachick/workflows/blob/c4c03dd9c5377b99ca53183897baaf53114b86db/.github/workflows/reusable-bump-flake-lock.yml))."

	t.Run("complete metadata without custom body", func(t *testing.T) {
		body, err := buildPRBody("", nil, completeMeta, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if body != expectedHeader {
			t.Errorf("expected %q, got %q", expectedHeader, body)
		}
	})

	t.Run("complete metadata with default body string behaves as empty", func(t *testing.T) {
		body, err := buildPRBody("This PR was generated automatically.", nil, completeMeta, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if body != expectedHeader {
			t.Errorf("expected %q, got %q", expectedHeader, body)
		}
	})

	t.Run("complete metadata with custom body appends note", func(t *testing.T) {
		body, err := buildPRBody("Sync CI dependencies with nixpkgs", nil, completeMeta, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expected := expectedHeader + "\n\nSync CI dependencies with nixpkgs"
		if body != expected {
			t.Errorf("expected %q, got %q", expected, body)
		}
	})

	t.Run("complete metadata with flake.lock updates appends compare section", func(t *testing.T) {
		updates := []flakeInputUpdate{
			{
				Node:   "nixpkgs",
				Owner:  "NixOS",
				Repo:   "nixpkgs",
				OldRev: "6dadaf4375be35033e1c84395adbd53ff5fded96",
				NewRev: "abcdef1234567890abcdef1234567890abcdef12",
			},
		}
		body, err := buildPRBody("Sync CI dependencies with nixpkgs", updates, completeMeta, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expected := expectedHeader +
			"\n\nSync CI dependencies with nixpkgs" +
			"\n\n### Updated `flake.lock` inputs\n\n" +
			"- `nixpkgs` (`NixOS/nixpkgs`): [`6dadaf4...abcdef1`](https://github.com/NixOS/nixpkgs/compare/6dadaf4375be35033e1c84395adbd53ff5fded96...abcdef1234567890abcdef1234567890abcdef12)"
		if body != expected {
			t.Errorf("expected %q, got %q", expected, body)
		}
	})

	t.Run("incomplete metadata fails fast in CI environment", func(t *testing.T) {
		incomplete := completeMeta
		incomplete.WorkflowSHA = ""
		_, err := buildPRBody("", nil, incomplete, true)
		if err == nil {
			t.Fatal("expected error when workflow metadata is incomplete in CI, got nil")
		}
	})

	t.Run("incomplete metadata falls back to default in non-CI environment", func(t *testing.T) {
		incomplete := workflowmeta.Metadata{}
		body, err := buildPRBody("", nil, incomplete, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if body != "This PR was generated automatically." {
			t.Errorf("expected default body, got %q", body)
		}

		bodyWithCustom, err := buildPRBody("Custom note", nil, incomplete, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expected := "This PR was generated automatically.\n\nCustom note"
		if bodyWithCustom != expected {
			t.Errorf("expected %q, got %q", expected, bodyWithCustom)
		}
	})
}
