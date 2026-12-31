package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kachick/workflows/internal/leakcheck"
	"github.com/kachick/workflows/internal/workflowmeta"
)

type fakeCall struct {
	name string
	args []string
}

type fakeRunner struct {
	runs    []fakeCall
	outputs map[string][]string
	runErr  map[string]error
	outErr  map[string]error
}

func callKey(name string, args ...string) string {
	return name + " " + strings.Join(args, " ")
}

func (f *fakeRunner) Run(_ context.Context, _ []string, name string, args ...string) error {
	f.runs = append(f.runs, fakeCall{name: name, args: slices.Clone(args)})
	if err, ok := f.runErr[callKey(name, args...)]; ok {
		return err
	}
	return nil
}

func (f *fakeRunner) Output(_ context.Context, _ []string, name string, args ...string) (string, error) {
	key := callKey(name, args...)
	if err, ok := f.outErr[key]; ok {
		return "", err
	}
	vals := f.outputs[key]
	if len(vals) == 0 {
		return "", nil
	}
	v := vals[0]
	if len(vals) > 1 {
		f.outputs[key] = vals[1:]
	}
	return v, nil
}

type fakeChecker struct {
	checked []string
	err     error
}

func (c *fakeChecker) Check(_ context.Context, input string) error {
	c.checked = append(c.checked, input)
	return c.err
}

func TestParseOnlyPackageChanged(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    bool
		wantErr bool
	}{
		{name: "empty status", input: "", want: false},
		{name: "only package file modified", input: " M pkgs/betterleaks/package.nix", want: true},
		{name: "only package file staged", input: "M  pkgs/betterleaks/package.nix", want: true},
		{name: "unexpected extra file", input: " M pkgs/betterleaks/package.nix\n?? stray.txt", wantErr: true},
		{name: "wrong file modified", input: " M flake.nix", wantErr: true},
		{name: "malformed line", input: "M", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOnlyPackageChanged(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (changed=%v)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelectTargetRelease(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	t.Run("picks highest stable release at or above min age and skips newer immature ones", func(t *testing.T) {
		releases := []githubRelease{
			// 1 second younger than 72h -> skipped
			{TagName: "v2.0.5", PublishedAt: now.Add(-72*time.Hour + time.Second).Format(time.RFC3339)},
			// Exactly 72h old -> eligible
			{TagName: "v2.0.4", PublishedAt: now.Add(-72 * time.Hour).Format(time.RFC3339)},
			// Prerelease and draft -> ignored
			{TagName: "v2.1.0-rc.1", Prerelease: true, PublishedAt: now.Add(-240 * time.Hour).Format(time.RFC3339)},
			{TagName: "v2.1.0", Draft: true, PublishedAt: now.Add(-240 * time.Hour).Format(time.RFC3339)},
			// Maintenance release on v1 line published later -> ignored (no downgrade)
			{TagName: "v1.10.2", PublishedAt: now.Add(-96 * time.Hour).Format(time.RFC3339)},
			// Current version -> ignored
			{TagName: "v2.0.3", PublishedAt: now.Add(-300 * time.Hour).Format(time.RFC3339)},
		}

		got, skipped, err := selectTargetRelease(releases, "2.0.3", now, defaultMinReleaseAge)
		if err != nil {
			t.Fatalf("selectTargetRelease error: %v", err)
		}
		if got != "2.0.4" {
			t.Errorf("got target %q, want %q", got, "2.0.4")
		}
		if !slices.Equal(skipped, []string{"2.0.5"}) {
			t.Errorf("got skippedRecent %v, want [2.0.5]", skipped)
		}
	})

	t.Run("skips future or malformed timestamps fail-closed", func(t *testing.T) {
		releases := []githubRelease{
			{TagName: "v2.0.5", PublishedAt: now.Add(time.Hour).Format(time.RFC3339)},
			{TagName: "v2.0.4", PublishedAt: "not-a-timestamp"},
		}
		got, skipped, err := selectTargetRelease(releases, "2.0.3", now, defaultMinReleaseAge)
		if err != nil {
			t.Fatalf("selectTargetRelease error: %v", err)
		}
		if got != "" {
			t.Errorf("expected empty target, got %q", got)
		}
		if !slices.Equal(skipped, []string{"2.0.5"}) {
			t.Errorf("got skippedRecent %v, want [2.0.5]", skipped)
		}
	})
}

func TestPlanUpdateNoChanges(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	t.Run("already at latest version", func(t *testing.T) {
		runner := &fakeRunner{
			outputs: map[string][]string{
				"git rev-parse --abbrev-ref HEAD":       {"main"},
				"nix eval --raw .#betterleaks.version":  {"2.0.3"},
				"gh api -X GET " + upstreamReleasesPath: {`[{"tag_name":"v2.0.3","draft":false,"prerelease":false,"published_at":"2026-12-16T18:33:24Z"}]`},
			},
		}
		cfg := &Config{Mode: ModePlan, BranchName: "bot-update-betterleaks", MinReleaseAge: defaultMinReleaseAge}
		plan, err := planUpdate(context.Background(), cfg, runner, &fakeChecker{}, func() time.Time { return now })
		if err != nil {
			t.Fatalf("planUpdate error: %v", err)
		}
		if plan.HasChanges {
			t.Fatalf("expected HasChanges=false, got %+v", plan)
		}
		if len(runner.runs) != 0 {
			t.Errorf("expected no git/nix-update calls when no update is eligible, got %+v", runner.runs)
		}
	})

	t.Run("skips release younger than min release age without running nix-update", func(t *testing.T) {
		runner := &fakeRunner{
			outputs: map[string][]string{
				"git rev-parse --abbrev-ref HEAD":      {"main"},
				"nix eval --raw .#betterleaks.version": {"2.0.3"},
				"gh api -X GET " + upstreamReleasesPath: {
					`[{"tag_name":"v2.0.4","draft":false,"prerelease":false,"published_at":"2026-12-30T12:00:00Z"}]`,
				},
			},
		}
		cfg := &Config{Mode: ModePlan, BranchName: "bot-update-betterleaks", MinReleaseAge: defaultMinReleaseAge}
		plan, err := planUpdate(context.Background(), cfg, runner, &fakeChecker{}, func() time.Time { return now })
		if err != nil {
			t.Fatalf("planUpdate error: %v", err)
		}
		if plan.HasChanges {
			t.Fatalf("expected HasChanges=false for immature release, got %+v", plan)
		}
		if len(runner.runs) != 0 {
			t.Errorf("expected no git/nix-update calls for immature release, got %+v", runner.runs)
		}
	})
}

func TestPlanUpdateSuccess(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "false")
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	const sha = "0123456789abcdef0123456789abcdef01234567"
	runner := &fakeRunner{
		outputs: map[string][]string{
			"git rev-parse --abbrev-ref HEAD": {"main"},
			"nix eval --raw .#betterleaks.version": {
				"2.0.3",
				"2.0.4",
			},
			"gh api -X GET " + upstreamReleasesPath: {
				`[{"tag_name":"v2.0.4","draft":false,"prerelease":false,"published_at":"2026-12-27T12:00:00Z"}]`,
			},
			"git -c core.quotePath=false status --porcelain=v1 --untracked-files=all": {" M pkgs/betterleaks/package.nix"},
			"git diff --cached":  {"-  version = \"2.0.3\";\n+  version = \"2.0.4\";"},
			"git rev-parse HEAD": {sha},
			"git symbolic-ref --short refs/remotes/origin/HEAD": {"origin/main"},
		},
	}
	checker := &fakeChecker{}
	cfg := &Config{Mode: ModePlan, BranchName: "bot-update-betterleaks", MinReleaseAge: defaultMinReleaseAge}

	plan, err := planUpdate(context.Background(), cfg, runner, checker, func() time.Time { return now })
	if err != nil {
		t.Fatalf("planUpdate error: %v", err)
	}
	if !plan.HasChanges {
		t.Fatalf("expected HasChanges=true")
	}
	if plan.OldVersion != "2.0.3" || plan.NewVersion != "2.0.4" {
		t.Errorf("unexpected versions: %s -> %s", plan.OldVersion, plan.NewVersion)
	}
	if plan.HeadCommit != sha {
		t.Errorf("got headCommit %q, want %q", plan.HeadCommit, sha)
	}
	if plan.PRTitle != "Update betterleaks to 2.0.4" {
		t.Errorf("unexpected PRTitle: %q", plan.PRTitle)
	}
	if !strings.Contains(plan.PRBody, "https://github.com/betterleaks/betterleaks/releases/tag/v2.0.4") {
		t.Errorf("expected release link in PRBody, got %q", plan.PRBody)
	}
	if len(checker.checked) != 4 {
		t.Errorf("expected 4 leakcheck inputs (commitTitle, prTitle, prBody, diff), got %d", len(checker.checked))
	}

	var ranUpdate, ranBuild, ranCommit bool
	for _, call := range runner.runs {
		if call.name == "nix-update" && slices.Equal(call.args, []string{"--flake", "--version=2.0.4", "betterleaks"}) {
			ranUpdate = true
		}
		if call.name == "nix" && slices.Equal(call.args, []string{"build", "--no-link", ".#betterleaks"}) {
			ranBuild = true
		}
		if call.name == "git" && slices.Equal(call.args, []string{"commit", "--no-gpg-sign", "-m", "Update betterleaks from 2.0.3 to 2.0.4"}) {
			ranCommit = true
		}
	}
	if !ranUpdate {
		t.Errorf("expected nix-update pinned to 2.0.4, got %+v", runner.runs)
	}
	if !ranBuild {
		t.Errorf("expected nix build verification before commit")
	}
	if !ranCommit {
		t.Errorf("expected git commit --no-gpg-sign")
	}
}

func TestPlanUpdateStopsOnLeak(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "false")
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	runner := &fakeRunner{
		outputs: map[string][]string{
			"git rev-parse --abbrev-ref HEAD": {"main"},
			"nix eval --raw .#betterleaks.version": {
				"2.0.3",
				"2.0.4",
			},
			"gh api -X GET " + upstreamReleasesPath: {
				`[{"tag_name":"v2.0.4","draft":false,"prerelease":false,"published_at":"2026-12-27T12:00:00Z"}]`,
			},
			"git -c core.quotePath=false status --porcelain=v1 --untracked-files=all": {" M pkgs/betterleaks/package.nix"},
			"git diff --cached": {"secret-diff"},
		},
	}
	checker := &fakeChecker{err: leakcheck.ErrLeakDetected}
	cfg := &Config{Mode: ModePlan, BranchName: "bot-update-betterleaks", MinReleaseAge: defaultMinReleaseAge}

	_, err := planUpdate(context.Background(), cfg, runner, checker, func() time.Time { return now })
	if !errors.Is(err, leakcheck.ErrLeakDetected) {
		t.Fatalf("expected ErrLeakDetected, got %v", err)
	}
}

func TestApplyUpdateCreateAndReusePR(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	plan := &ExecutionPlan{
		HasChanges:    true,
		DefaultBranch: "main",
		HeadCommit:    sha,
		OldVersion:    "2.0.3",
		NewVersion:    "2.0.4",
		PRTitle:       "Update betterleaks to 2.0.4",
		PRBody:        "body",
	}
	cfg := &Config{Mode: ModeApply, BranchName: "bot-update-betterleaks"}

	t.Run("creates new PR with random suffix", func(t *testing.T) {
		runner := &fakeRunner{
			outputs: map[string][]string{
				"git rev-parse HEAD": {sha},
				"gh pr list --author @me --state open --limit 100 --json headRefName": {"[]"},
			},
		}
		err := applyUpdate(context.Background(), cfg, runner, plan, func() (string, error) { return "a1b2c3", nil })
		if err != nil {
			t.Fatalf("applyUpdate error: %v", err)
		}
		wantPush := fakeCall{name: "git", args: []string{"push", "origin", sha + ":refs/heads/bot-update-betterleaks-a1b2c3", "--force"}}
		wantPR := fakeCall{name: "gh", args: []string{"pr", "create", "--base", "main", "--head", "bot-update-betterleaks-a1b2c3", "--title", plan.PRTitle, "--body", plan.PRBody}}
		if !slices.ContainsFunc(runner.runs, func(c fakeCall) bool { return c.name == wantPush.name && slices.Equal(c.args, wantPush.args) }) {
			t.Errorf("missing expected push call, got %+v", runner.runs)
		}
		if !slices.ContainsFunc(runner.runs, func(c fakeCall) bool { return c.name == wantPR.name && slices.Equal(c.args, wantPR.args) }) {
			t.Errorf("missing expected pr create call, got %+v", runner.runs)
		}
	})

	t.Run("reuses existing open PR branch", func(t *testing.T) {
		runner := &fakeRunner{
			outputs: map[string][]string{
				"git rev-parse HEAD": {sha},
				"gh pr list --author @me --state open --limit 100 --json headRefName": {`[{"headRefName":"bot-update-betterleaks-deadbe"}]`},
			},
		}
		err := applyUpdate(context.Background(), cfg, runner, plan, func() (string, error) { return "ffffff", nil })
		if err != nil {
			t.Fatalf("applyUpdate error: %v", err)
		}
		wantEdit := fakeCall{name: "gh", args: []string{"pr", "edit", "bot-update-betterleaks-deadbe", "--title", plan.PRTitle, "--body", plan.PRBody}}
		if !slices.ContainsFunc(runner.runs, func(c fakeCall) bool { return c.name == wantEdit.name && slices.Equal(c.args, wantEdit.args) }) {
			t.Errorf("missing expected pr edit call, got %+v", runner.runs)
		}
	})

	t.Run("rejects HEAD mismatch", func(t *testing.T) {
		runner := &fakeRunner{
			outputs: map[string][]string{
				"git rev-parse HEAD": {"ffffffffffffffffffffffffffffffffffffffff"},
			},
		}
		if err := applyUpdate(context.Background(), cfg, runner, plan, func() (string, error) { return "a1b2c3", nil }); err == nil {
			t.Fatal("expected error for HEAD mismatch, got nil")
		}
	})
}

func TestReadWritePlanFileRejectsUnknownMembers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "plan.json")
	orig := &ExecutionPlan{
		HasChanges:    true,
		DefaultBranch: "main",
		HeadCommit:    "0123456789abcdef0123456789abcdef01234567",
		OldVersion:    "2.0.3",
		NewVersion:    "2.0.4",
		PRTitle:       "Update betterleaks to 2.0.4",
		PRBody:        "body",
	}
	if err := writePlanFile(p, orig); err != nil {
		t.Fatalf("writePlanFile error: %v", err)
	}
	got, err := readPlanFile(p)
	if err != nil {
		t.Fatalf("readPlanFile error: %v", err)
	}
	if *got != *orig {
		t.Errorf("round-trip mismatch: got %+v, want %+v", *got, *orig)
	}
}

func TestBuildMessagesCI(t *testing.T) {
	t.Run("rejects incomplete workflow metadata in CI", func(t *testing.T) {
		_, _, _, err := buildMessages("2.0.3", "2.0.4", workflowmeta.Metadata{}, true)
		if err == nil {
			t.Fatal("expected error for incomplete CI metadata, got nil")
		}
	})

	t.Run("includes provenance link when CI metadata is complete", func(t *testing.T) {
		meta := workflowmeta.Metadata{
			ServerURL:          "https://github.com",
			Repository:         "kachick/workflows",
			RunID:              "12345",
			WorkflowRepository: "kachick/workflows",
			WorkflowSHA:        "0123456789abcdef0123456789abcdef01234567",
			WorkflowFilePath:   ".github/workflows/update-betterleaks.yml",
		}
		_, _, body, err := buildMessages("2.0.3", "2.0.4", meta, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(body, "https://github.com/kachick/workflows/actions/runs/12345") {
			t.Errorf("expected run provenance link in body, got %q", body)
		}
	})
}
