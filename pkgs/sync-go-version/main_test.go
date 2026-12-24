package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseGoVersion(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{
			name:  "stable release",
			input: "go version go1.27.5 linux/amd64",
			want:  "1.27.5",
		},
		{
			name:  "release candidate",
			input: "go version go1.28rc1 darwin/arm64\n",
			want:  "1.28rc1",
		},
		{
			name:    "unexpected format",
			input:   "1.27.5",
			wantErr: true,
		},
		{
			name:    "missing go prefix",
			input:   "go version 1.27.5 linux/amd64",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseGoVersion(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %q", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("parseGoVersion(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestWithLocalToolchain(t *testing.T) {
	got := withLocalToolchain([]string{"PATH=/bin", "GOTOOLCHAIN=auto", "FOO=bar"})
	want := []string{"PATH=/bin", "FOO=bar", "GOTOOLCHAIN=local"}
	if !slices.Equal(got, want) {
		t.Errorf("withLocalToolchain() = %v, want %v", got, want)
	}
}

type fakeRunner struct {
	versionOut string
	calls      []string
	envs       [][]string
}

func (f *fakeRunner) RunInDir(_ context.Context, dir string, env []string, name string, args ...string) error {
	f.calls = append(f.calls, fmt.Sprintf("%s: %s %s", dir, name, strings.Join(args, " ")))
	f.envs = append(f.envs, env)
	return nil
}

func (f *fakeRunner) Output(_ context.Context, env []string, name string, args ...string) (string, error) {
	f.calls = append(f.calls, fmt.Sprintf("%s %s", name, strings.Join(args, " ")))
	f.envs = append(f.envs, env)
	return f.versionOut, nil
}

func TestExecuteOrderingAndValidation(t *testing.T) {
	t.Run("requires at least one directory", func(t *testing.T) {
		runner := &fakeRunner{versionOut: "go version go1.27.5 linux/amd64"}
		if err := execute(context.Background(), nil, runner, nil); err == nil {
			t.Fatal("expected error when no directories are given, got nil")
		}
	})

	t.Run("fails closed when directory has neither go.mod nor go.work", func(t *testing.T) {
		emptyDir := t.TempDir()
		runner := &fakeRunner{versionOut: "go version go1.27.5 linux/amd64"}
		if err := execute(context.Background(), []string{emptyDir}, runner, nil); err == nil {
			t.Fatal("expected error for directory without go.mod or go.work, got nil")
		}
	})

	t.Run("updates go.mod before syncing go.work with GOTOOLCHAIN=local", func(t *testing.T) {
		root := t.TempDir()
		modA := filepath.Join(root, "pkgs", "a")
		modB := filepath.Join(root, "pkgs", "b")
		if err := os.MkdirAll(modA, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(modB, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.27.1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modA, "go.mod"), []byte("module a\n\ngo 1.27.1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modB, "go.mod"), []byte("module b\n\ngo 1.27.1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		runner := &fakeRunner{versionOut: "go version go1.27.5 linux/amd64"}
		err := execute(context.Background(), []string{root, modA, modB}, runner, []string{"GOTOOLCHAIN=auto"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		wantCalls := []string{
			"go version",
			fmt.Sprintf("%s: go get go@1.27.5", modA),
			fmt.Sprintf("%s: go get go@1.27.5", modB),
			fmt.Sprintf("%s: go work use", root),
		}
		if !slices.Equal(runner.calls, wantCalls) {
			t.Errorf("calls = %v, want %v", runner.calls, wantCalls)
		}
		for i, env := range runner.envs {
			if !slices.Contains(env, "GOTOOLCHAIN=local") {
				t.Errorf("call %d missing GOTOOLCHAIN=local: %v", i, env)
			}
		}
	})
}
