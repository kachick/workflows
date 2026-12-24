package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type commandRunner interface {
	RunInDir(ctx context.Context, dir string, env []string, name string, args ...string) error
	Output(ctx context.Context, env []string, name string, args ...string) (string, error)
}

type defaultCommandRunner struct{}

func (defaultCommandRunner) RunInDir(ctx context.Context, dir string, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (defaultCommandRunner) Output(ctx context.Context, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// withLocalToolchain prevents Go from silently downloading a different toolchain.
func withLocalToolchain(env []string) []string {
	filtered := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, "GOTOOLCHAIN=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, "GOTOOLCHAIN=local")
}

func parseGoVersion(output string) (string, error) {
	fields := strings.Fields(strings.TrimSpace(output))
	if len(fields) < 3 || fields[0] != "go" || fields[1] != "version" {
		return "", fmt.Errorf("unexpected go version output: %q", output)
	}
	ver := strings.TrimPrefix(fields[2], "go")
	if ver == "" || ver == fields[2] || ver[0] < '0' || ver[0] > '9' {
		return "", fmt.Errorf("unexpected go version token %q in %q", fields[2], output)
	}
	return ver, nil
}

func fileExists(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return !info.IsDir(), nil
}

func execute(ctx context.Context, dirs []string, runner commandRunner, baseEnv []string) error {
	if len(dirs) == 0 {
		return errors.New("at least one target directory is required")
	}

	env := withLocalToolchain(baseEnv)
	versionOutput, err := runner.Output(ctx, env, "go", "version")
	if err != nil {
		return fmt.Errorf("failed to run go version: %w", err)
	}
	goVersion, err := parseGoVersion(versionOutput)
	if err != nil {
		return err
	}

	var modDirs []string
	var workDirs []string
	for _, dir := range dirs {
		cleanDir := filepath.Clean(dir)
		hasMod, err := fileExists(filepath.Join(cleanDir, "go.mod"))
		if err != nil {
			return fmt.Errorf("failed to stat go.mod in %s: %w", cleanDir, err)
		}
		hasWork, err := fileExists(filepath.Join(cleanDir, "go.work"))
		if err != nil {
			return fmt.Errorf("failed to stat go.work in %s: %w", cleanDir, err)
		}
		if !hasMod && !hasWork {
			return fmt.Errorf("directory %s has neither go.mod nor go.work", cleanDir)
		}
		if hasMod {
			modDirs = append(modDirs, cleanDir)
		}
		if hasWork {
			workDirs = append(workDirs, cleanDir)
		}
	}

	// Update go.mod files before running go work use so go.work picks up the new version.
	for _, dir := range modDirs {
		if err := runner.RunInDir(ctx, dir, env, "go", "get", "go@"+goVersion); err != nil {
			return fmt.Errorf("failed to update go.mod in %s to go@%s: %w", dir, goVersion, err)
		}
	}

	for _, dir := range workDirs {
		if err := runner.RunInDir(ctx, dir, env, "go", "work", "use"); err != nil {
			return fmt.Errorf("failed to sync go.work in %s: %w", dir, err)
		}
	}

	return nil
}

func main() {
	fs := flag.NewFlagSet("sync-go-version", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s <dir>...\n", fs.Name())
		fmt.Fprintln(os.Stderr, "Updates go.mod and go.work files in the given directories to match the go binary on PATH.")
	}
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}
	if err := execute(context.Background(), fs.Args(), defaultCommandRunner{}, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
