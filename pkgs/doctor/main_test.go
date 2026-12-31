package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTempFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func findRules(findings []finding) []string {
	rules := make([]string, 0, len(findings))
	for _, f := range findings {
		rules = append(rules, f.Rule)
	}
	return rules
}

func TestScanRepoCleanCaller(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, "go.sum", "example.com/mod v1.0.0 h1:abc\n")
	writeTempFile(t, dir, ".github/workflows/merge-bot-pr.yml", `name: Automerge
on:
  schedule:
    - cron: '46 */6 * * *'
      timezone: 'Asia/Tokyo'
  workflow_dispatch:
  push:
    branches: [main]
    paths:
      - '.github/workflows/merge-bot-pr.yml'

permissions:
  contents: read
  pull-requests: read
  checks: read
  statuses: read

concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: false

jobs:
  automerge:
    uses: kachick/workflows/.github/workflows/reusable-automerge.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
      environment: bot
      llm-veto: true
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.SAMU_APP_PRIVATE_KEY }}
      GEMINI_API_KEY: ${{ secrets.GEMINI_API_KEY }}
`)
	writeTempFile(t, dir, ".github/workflows/update-flake-lock.yml", `name: Bump
on:
  schedule:
    - cron: '17 9 * * *'
      timezone: 'Asia/Tokyo'
  workflow_dispatch:

permissions:
  contents: read

concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: false

jobs:
  bump:
    uses: kachick/workflows/.github/workflows/reusable-bump-flake-lock.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
      environment: bot
      fail-on-go-sum-change: true
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.SAMU_APP_PRIVATE_KEY }}
`)

	writeTempFile(t, dir, ".github/workflows/scan-secrets.yml", `name: Secrets
on:
  pull_request:

permissions:
  contents: read

jobs:
  betterleaks:
    uses: kachick/workflows/.github/workflows/reusable-betterleaks.yml@main
    with:
      config-path: '.betterleaks.toml'
`)

	res, err := scanRepo(dir)
	if err != nil {
		t.Fatalf("scanRepo error: %v", err)
	}
	if res.WorkflowsChecked != 3 || res.CallerJobs != 3 {
		t.Fatalf("unexpected counts: workflows=%d jobs=%d", res.WorkflowsChecked, res.CallerJobs)
	}
	if len(res.Findings) != 0 {
		t.Fatalf("expected 0 findings, got: %+v", res.Findings)
	}
	if len(res.EnvUsages) != 2 {
		t.Fatalf("expected 2 env usages, got %d", len(res.EnvUsages))
	}
}

func TestScanRepoFindings(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, "go.sum", "")
	writeTempFile(t, dir, ".github/workflows/automerge.yml", `name: Automerge
on:
  schedule:
    - cron: '46 */6 * * *'
  pull_request:
    paths:
      - '.github/workflows/automerge.yml'

permissions:
  contents: read

jobs:
  automerge:
    uses: kachick/workflows/.github/workflows/reusable-automerge.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
      llm-veto: true
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.SAMU_APP_PRIVATE_KEY }}
`)
	writeTempFile(t, dir, ".github/workflows/bump.yml", `name: Bump
on:
  schedule:
    - cron: '17 9 1 * *'
      timezone: 'Asia/Tokyo'

permissions:
  contents: read

concurrency:
  group: bump

jobs:
  bump:
    uses: kachick/workflows/.github/workflows/reusable-bump-flake-lock.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.SAMU_APP_PRIVATE_KEY }}
`)
	writeTempFile(t, dir, ".github/workflows/bad.yml", `name: Bad
on: [pull_request_target]
jobs:
  stale:
    uses: kachick/workflows/.github/workflows/reusable-does-not-exist.yml@main
`)
	writeTempFile(t, dir, ".github/workflows/scan-secrets.yml", `name: Secrets
on:
  pull_request:
jobs:
  betterleaks:
    uses: kachick/workflows/.github/workflows/reusable-betterleaks.yml@main
    with:
      betterleaks-version: '2.0.3'
`)

	res, err := scanRepo(dir)
	if err != nil {
		t.Fatalf("scanRepo error: %v", err)
	}

	got := findRules(res.Findings)
	want := []string{
		"automerge-missing-environment",
		"automerge-pull-request-trigger",
		"automerge-llm-veto-missing-secret",
		"automerge-missing-read-permissions",
		"schedule-missing-timezone",
		"missing-concurrency",
		"bump-missing-environment",
		"bump-missing-fail-on-go-sum-change",
		"dangerous-trigger",
		"unknown-reusable-workflow",
		"betterleaks-removed-version-input",
	}
	for _, rule := range want {
		if !slices.Contains(got, rule) {
			t.Errorf("expected rule %q in findings, got %v", rule, got)
		}
	}
}

func TestScanRepoNoGoSumSkipsGoSumRule(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, ".github/workflows/bump.yml", `name: Bump
on:
  schedule:
    - cron: '17 9 1 * *'
      timezone: 'Asia/Tokyo'

permissions:
  contents: read

concurrency:
  group: bump

jobs:
  bump:
    uses: kachick/workflows/.github/workflows/reusable-bump-flake-lock.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
      environment: bot
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.SAMU_APP_PRIVATE_KEY }}
`)

	res, err := scanRepo(dir)
	if err != nil {
		t.Fatalf("scanRepo error: %v", err)
	}
	if len(res.Findings) != 0 {
		t.Fatalf("expected 0 findings without go.sum, got %+v", res.Findings)
	}
}

func TestScanRepoBetterleaksV2ConfigChecks(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, ".betterleaks.toml", "[extend]\nuseDefault = true\n\n[allowlist]\npaths = [\"^dist/\"]\n")
	writeTempFile(t, dir, ".betterleaksignore", "deadbeef\n")
	writeTempFile(t, dir, ".github/workflows/betterleaks.yml", `name: Betterleaks
on: [push, pull_request]
permissions:
  contents: read
jobs:
  betterleaks:
    uses: kachick/workflows/.github/workflows/reusable-betterleaks.yml@main
`)

	res, err := scanRepo(dir)
	if err != nil {
		t.Fatalf("scanRepo error: %v", err)
	}
	var got []string
	for _, f := range res.Findings {
		got = append(got, f.Rule)
	}
	for _, want := range []string{
		"betterleaks-missing-config-path",
		"betterleaks-missing-ignore-file",
		"betterleaks-legacy-allowlist",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("expected rule %q in findings, got %v", want, got)
		}
	}

	// Migrating to v2 filter + passing both inputs clears all findings.
	writeTempFile(t, dir, ".betterleaks.toml", "filter = '''attributes[\"path\"] startsWith \"dist/\"'''\n[extend]\nuseDefault = true\n")
	writeTempFile(t, dir, ".github/workflows/betterleaks.yml", `name: Betterleaks
on: [push, pull_request]
permissions:
  contents: read
jobs:
  betterleaks:
    uses: kachick/workflows/.github/workflows/reusable-betterleaks.yml@main
    with:
      config-path: '.betterleaks.toml'
      ignore-file: '.betterleaksignore'
`)

	res, err = scanRepo(dir)
	if err != nil {
		t.Fatalf("scanRepo after fix error: %v", err)
	}
	if len(res.Findings) != 0 {
		t.Fatalf("expected 0 findings after v2 migration, got %+v", res.Findings)
	}
}

func TestScanRepoSecretsInheritAndJobPermissions(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, ".github/workflows/automerge.yml", `name: Automerge
on:
  workflow_dispatch:

permissions:
  contents: read

concurrency:
  group: automerge

jobs:
  automerge:
    permissions:
      contents: read
      pull-requests: read
      checks: read
      statuses: read
    uses: kachick/workflows/.github/workflows/reusable-automerge.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
      environment: bot
      llm-veto: true
    secrets: inherit
`)

	res, err := scanRepo(dir)
	if err != nil {
		t.Fatalf("scanRepo error: %v", err)
	}
	if len(res.Findings) != 0 {
		t.Fatalf("expected 0 findings, got %+v", res.Findings)
	}
}

func TestRunStrictAndJSONOutput(t *testing.T) {
	dir := t.TempDir()
	writeTempFile(t, dir, ".github/workflows/bump.yml", `name: Bump
on:
  workflow_dispatch:

permissions:
  contents: read

concurrency:
  group: bump

jobs:
  bump:
    uses: kachick/workflows/.github/workflows/reusable-bump-flake-lock.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.SAMU_APP_PRIVATE_KEY }}
`)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"--format", "json", dir}, &stdout, &stderr, defaultCommandRunner)
	if code != 0 {
		t.Fatalf("expected exit 0 for warn-only without --strict, got %d (stderr: %s)", code, stderr.String())
	}

	var report jsonReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode json report: %v\noutput: %s", err, stdout.String())
	}
	if len(report.Findings) != 1 || report.Findings[0].Rule != "bump-missing-environment" {
		t.Fatalf("unexpected json findings: %+v", report.Findings)
	}

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"--strict", dir}, &stdout, &stderr, defaultCommandRunner)
	if code != 1 {
		t.Fatalf("expected exit 1 with --strict on warning, got %d", code)
	}
}

func TestCheckGitHubState(t *testing.T) {
	t.Run("missing env, unprotected env, missing env secret, and leftover repo secret", func(t *testing.T) {
		fake := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "gh" {
				return nil, fmt.Errorf("unexpected command %s", name)
			}
			endpoint := args[len(args)-1]
			switch endpoint {
			case "repos/kachick/dotfiles/environments":
				return []byte(`{
					"environments": [
						{"name": "unprotected", "deployment_branch_policy": null}
					]
				}`), nil
			case "repos/kachick/dotfiles/actions/secrets":
				return []byte(`{"secrets": [{"name": "SAMU_APP_PRIVATE_KEY"}]}`), nil
			case "repos/kachick/dotfiles/environments/unprotected/secrets":
				return []byte(`{"secrets": []}`), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", endpoint)
			}
		}

		usages := []envUsage{
			{
				File:        ".github/workflows/a.yml",
				Line:        10,
				Job:         "bump",
				Environment: "bot",
				SecretRefs:  []string{"SAMU_APP_PRIVATE_KEY"},
			},
			{
				File:        ".github/workflows/b.yml",
				Line:        12,
				Job:         "automerge",
				Environment: "unprotected",
				SecretRefs:  []string{"SAMU_APP_PRIVATE_KEY"},
			},
		}

		findings, err := checkGitHubState(context.Background(), fake, "kachick/dotfiles", usages)
		if err != nil {
			t.Fatalf("checkGitHubState error: %v", err)
		}
		got := findRules(findings)
		for _, want := range []string{
			"github-environment-missing",
			"github-environment-no-branch-policy",
			"github-environment-secret-missing",
			"github-repo-secret-leftover",
		} {
			if !slices.Contains(got, want) {
				t.Errorf("expected rule %q, got %v", want, got)
			}
		}
	})

	t.Run("clean environment setup", func(t *testing.T) {
		fake := func(_ context.Context, name string, args ...string) ([]byte, error) {
			endpoint := args[len(args)-1]
			switch endpoint {
			case "repos/kachick/dotfiles/environments":
				return []byte(`{
					"environments": [
						{"name": "bot", "deployment_branch_policy": {"protected_branches": false, "custom_branch_policies": true}}
					]
				}`), nil
			case "repos/kachick/dotfiles/actions/secrets":
				return []byte(`{"secrets": []}`), nil
			case "repos/kachick/dotfiles/environments/bot/secrets":
				return []byte(`{"secrets": [{"name": "SAMU_APP_PRIVATE_KEY"}, {"name": "GEMINI_API_KEY"}]}`), nil
			default:
				return nil, fmt.Errorf("unexpected endpoint %s", endpoint)
			}
		}

		usages := []envUsage{
			{
				File:        ".github/workflows/merge-bot-pr.yml",
				Line:        20,
				Job:         "automerge",
				Environment: "bot",
				SecretRefs:  []string{"GEMINI_API_KEY", "SAMU_APP_PRIVATE_KEY"},
			},
		}

		findings, err := checkGitHubState(context.Background(), fake, "kachick/dotfiles", usages)
		if err != nil {
			t.Fatalf("checkGitHubState error: %v", err)
		}
		if len(findings) != 0 {
			t.Fatalf("expected 0 findings, got %+v", findings)
		}
	})
}

func TestDetectGitHubRepo(t *testing.T) {
	cases := []struct {
		remote  string
		want    string
		wantErr bool
	}{
		{remote: "https://github.com/kachick/dotfiles.git\n", want: "kachick/dotfiles"},
		{remote: "git@github.com:kachick/dotfiles.git\n", want: "kachick/dotfiles"},
		{remote: "ssh://git@github.com/kachick/workflows\n", want: "kachick/workflows"},
		{remote: "https://example.com/kachick/dotfiles.git\n", wantErr: true},
	}

	for _, tc := range cases {
		fake := func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(tc.remote), nil
		}
		got, err := detectGitHubRepo(context.Background(), fake, t.TempDir())
		if tc.wantErr {
			if err == nil {
				t.Errorf("remote %q: expected error, got %q", tc.remote, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("remote %q: unexpected error: %v", tc.remote, err)
			continue
		}
		if got != tc.want {
			t.Errorf("remote %q: got %q, want %q", tc.remote, got, tc.want)
		}
	}
}

func parseWorkflowCallInputs(content string) map[string]bool {
	inputs := make(map[string]bool)
	scanner := bufio.NewScanner(strings.NewReader(content))
	inWorkflowCall := false
	inInputs := false
	inputsIndent := -1
	inputKeyIndent := -1

	for scanner.Scan() {
		raw := scanner.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		line := stripYAMLComment(trimmed)

		if indent == 0 {
			inWorkflowCall = false
			inInputs = false
			continue
		}
		if line == "workflow_call:" {
			inWorkflowCall = true
			inInputs = false
			continue
		}
		if !inWorkflowCall {
			continue
		}
		if line == "inputs:" {
			inInputs = true
			inputsIndent = indent
			inputKeyIndent = -1
			continue
		}
		if inInputs {
			if indent <= inputsIndent {
				inInputs = false
				continue
			}
			if inputKeyIndent < 0 {
				inputKeyIndent = indent
			}
			if indent == inputKeyIndent {
				if key, _, ok := splitYAMLKeyValue(line); ok {
					inputs[key] = true
				}
			}
		}
	}
	return inputs
}

func TestKnownCatalogMatchesWorkflows(t *testing.T) {
	if os.Getenv("MINIMIZED_ASSETS") != "" {
		t.Skip("skipping workflow catalog check because non-Go assets are excluded from fileset")
	}

	workflowDir := filepath.Join("..", "..", ".github", "workflows")
	entries, err := os.ReadDir(workflowDir)
	if err != nil {
		t.Fatalf("read %s: %v", workflowDir, err)
	}

	found := make(map[string]bool)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "reusable-") || !strings.HasSuffix(name, ".yml") {
			continue
		}
		short := strings.TrimSuffix(strings.TrimPrefix(name, "reusable-"), ".yml")
		found[short] = true
		if !knownReusableWorkflows[short] {
			t.Errorf("reusable workflow %q exists in .github/workflows/ but is missing from knownReusableWorkflows", short)
		}
	}

	for known := range knownReusableWorkflows {
		if !found[known] {
			t.Errorf("knownReusableWorkflows contains %q, which does not exist in .github/workflows/", known)
		}
	}

	requiredInputs := map[string][]string{
		"automerge":       {"app-id", "environment", "llm-veto"},
		"bump-flake-lock": {"app-id", "environment", "fail-on-go-sum-change"},
	}
	for wf, keys := range requiredInputs {
		path := filepath.Join(workflowDir, "reusable-"+wf+".yml")
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		inputs := parseWorkflowCallInputs(string(content))
		for _, key := range keys {
			if !inputs[key] {
				t.Errorf("%s is missing input %q referenced by doctor rules", path, key)
			}
		}
	}
}
