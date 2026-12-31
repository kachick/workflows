package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiscoverDependentReposPaginationAndFiltering(t *testing.T) {
	newRunner := func() commandRunner {
		calls := 0
		return func(_ context.Context, _ string, name string, args ...string) cmdResult {
			if name != "gh" {
				t.Fatalf("unexpected binary %q", name)
			}
			calls++
			switch calls {
			case 1:
				return cmdResult{Stdout: []byte(`{
				"data": {
					"viewer": {
						"repositories": {
							"pageInfo": {"hasNextPage": true, "endCursor": "cursor-1"},
							"nodes": [
								{
									"nameWithOwner": "kachick/alpha",
									"isPrivate": false,
									"owner": {"login": "kachick"},
									"workflows": {
										"entries": [
											{"name": "automerge.yml", "object": {"text": "uses: kachick/workflows/.github/workflows/reusable-automerge.yml@main"}}
										]
									}
								},
								{
									"nameWithOwner": "kachick/secret-app",
									"isPrivate": true,
									"owner": {"login": "kachick"},
									"workflows": {
										"entries": [
											{"name": "automerge.yml", "object": {"text": "uses: kachick/workflows/.github/workflows/reusable-automerge.yml@main"}}
										]
									}
								},
								{
									"nameWithOwner": "other/ignored",
									"isPrivate": false,
									"owner": {"login": "other"},
									"workflows": {
										"entries": [
											{"name": "automerge.yml", "object": {"text": "uses: kachick/workflows/.github/workflows/reusable-automerge.yml@main"}}
										]
									}
								}
							]
						}
					}
				}
			}`)}
			case 2:
				if !slices.Contains(args, "cursor=cursor-1") {
					t.Fatalf("expected cursor-1 in second call, got %v", args)
				}
				return cmdResult{Stdout: []byte(`{
				"data": {
					"viewer": {
						"repositories": {
							"pageInfo": {"hasNextPage": false, "endCursor": ""},
							"nodes": [
								{
									"nameWithOwner": "kachick/beta",
									"isPrivate": false,
									"owner": {"login": "kachick"},
									"workflows": {
										"entries": [
											{"name": "ci.yml", "object": {"text": "uses: actions/checkout@v6"}}
										]
									}
								},
								{
									"nameWithOwner": "kachick/gamma",
									"isPrivate": false,
									"owner": {"login": "kachick"},
									"workflows": {
										"entries": [
											{"name": "nix-diff.yml", "object": {"text": "uses: kachick/workflows/.github/workflows/reusable-nix-diff-closures.yml@main"}}
										]
									}
								}
							]
						}
					}
				}
			}`)}
			default:
				t.Fatalf("unexpected call count %d", calls)
				return cmdResult{}
			}
		}
	}

	cases := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "default public excludes private",
			args: []string{"discover", "--owner", "kachick", "--include-self"},
			want: []string{"kachick/alpha", "kachick/gamma", "kachick/workflows"},
		},
		{
			name: "private returns only private repos",
			args: []string{"discover", "--owner", "kachick", "--visibility", "private"},
			want: []string{"kachick/secret-app"},
		},
		{
			name: "all returns public and private repos",
			args: []string{"discover", "--owner", "kachick", "--visibility", "all"},
			want: []string{"kachick/alpha", "kachick/gamma", "kachick/secret-app"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tc.args, &stdout, &stderr, newRunner())
			if code != 0 {
				t.Fatalf("discover failed with code %d: %s", code, stderr.String())
			}

			var out reposConfigOutput
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
				t.Fatalf("unmarshal discover JSON: %v", err)
			}
			if !slices.Equal(out.Repos, tc.want) {
				t.Fatalf("got %v, want %v", out.Repos, tc.want)
			}
		})
	}

	t.Run("invalid visibility fails closed", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"discover", "--visibility", "internal"}, &stdout, &stderr, newRunner())
		if code != 2 {
			t.Fatalf("expected exit 2 for invalid visibility, got %d", code)
		}
	})
}

func TestParseChangedWorkflowFiles(t *testing.T) {
	raw := strings.Join([]string{
		" M .github/workflows/automerge.yml",
		"?? .github/workflows/new.yaml",
		"R  .github/workflows/renamed.yml",
		".github/workflows/old.yml",
		" D .github/workflows/deleted.yml",
		" M README.md",
	}, "\x00") + "\x00"

	got := parseChangedWorkflowFiles([]byte(raw))
	want := []string{
		".github/workflows/automerge.yml",
		".github/workflows/new.yaml",
		".github/workflows/renamed.yml",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestVerifyRepoChangedOnlySeparatesUnrelatedGhadiagErrors(t *testing.T) {
	repoDir := t.TempDir()
	wfDir := filepath.Join(repoDir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatalf("mkdir workflows: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "dprint.jsonc"), []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("write dprint.jsonc: %v", err)
	}

	runner := func(_ context.Context, _ string, name string, args ...string) cmdResult {
		switch name {
		case "doctor":
			return cmdResult{Stdout: []byte(`{"workflows_checked": 2, "caller_jobs": 2, "findings": [{"rule":"automerge-missing-environment","severity":"warn","file":".github/workflows/automerge.yml","message":"missing env"}]}`)}
		case "git":
			return cmdResult{Stdout: []byte(" M .github/workflows/automerge.yml\x00")}
		case "ghadiag":
			return cmdResult{
				ExitCode: 1,
				Err:      errors.New("exit status 1"),
				Stdout: []byte(`[
					{"filePath":".github/workflows/automerge.yml","isValid":true,"diagnostics":[]},
					{"filePath":".github/workflows/unrelated.yml","isValid":false,"diagnostics":[
						{"filePath":".github/workflows/unrelated.yml","message":"pre-existing error","line":10,"column":5,"severity":"error"}
					]}
				]`),
			}
		case "dprint":
			return cmdResult{ExitCode: 0}
		default:
			t.Fatalf("unexpected binary %q (%v)", name, args)
			return cmdResult{}
		}
	}

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"verify", "--changed-only", "--format", "json", repoDir}, &stdout, &stderr, runner)
	if code != 0 {
		t.Fatalf("expected verify to succeed when only unrelated file has ghadiag error; code=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}

	var rep verifyReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal verify report: %v", err)
	}
	if !rep.OK || !rep.DprintChecked || len(rep.GhadiagErrors) != 0 || len(rep.GhadiagOtherErrors) != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestVerifyRepoFailsOnChangedGhadiagError(t *testing.T) {
	repoDir := t.TempDir()

	runner := func(_ context.Context, _ string, name string, _ ...string) cmdResult {
		switch name {
		case "doctor":
			return cmdResult{Stdout: []byte(`{"workflows_checked": 1, "caller_jobs": 1, "findings": []}`)}
		case "git":
			return cmdResult{Stdout: []byte(" M .github/workflows/scan-secrets.yml\x00")}
		case "ghadiag":
			return cmdResult{
				ExitCode: 1,
				Err:      errors.New("exit status 1"),
				Stdout: []byte(`[
					{"filePath":".github/workflows/scan-secrets.yml","isValid":false,"diagnostics":[
						{"filePath":".github/workflows/scan-secrets.yml","message":"Invalid input, betterleaks-version","line":9,"column":28,"severity":"error"}
					]}
				]`),
			}
		default:
			t.Fatalf("unexpected binary %q", name)
			return cmdResult{}
		}
	}

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"verify", "--changed-only", "--format", "json", repoDir}, &stdout, &stderr, runner)
	if code != 1 {
		t.Fatalf("expected verify failure code 1, got %d (stderr=%s)", code, stderr.String())
	}

	var rep verifyReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal verify report: %v", err)
	}
	if rep.OK || len(rep.GhadiagErrors) != 1 {
		t.Fatalf("expected blocking ghadiag error, got %+v", rep)
	}
}
