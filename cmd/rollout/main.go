package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

type cmdResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	Err      error
}

type commandRunner func(ctx context.Context, dir, name string, args ...string) cmdResult

func defaultCommandRunner(ctx context.Context, dir, name string, args ...string) cmdResult {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		exitCode = -1
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			exitCode = exitErr.ExitCode()
		}
	}
	return cmdResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		ExitCode: exitCode,
		Err:      err,
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, "Usage: rollout <subcommand> [options]\n\n")
	fmt.Fprintf(w, "Deterministic helper for rolling out kachick/workflows updates across repositories.\n\n")
	fmt.Fprintf(w, "Subcommands:\n")
	fmt.Fprintf(w, "  discover    List active GitHub repositories referencing kachick/workflows as git x repos config JSON\n")
	fmt.Fprintf(w, "  verify      Run doctor, ghadiag, dprint, and optional task check in a target repository\n")
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, runner commandRunner) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	case "discover":
		return runDiscover(ctx, args[1:], stdout, stderr, runner)
	case "verify":
		return runVerify(ctx, args[1:], stdout, stderr, runner)
	default:
		fmt.Fprintf(stderr, "Error: unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr, defaultCommandRunner))
}
