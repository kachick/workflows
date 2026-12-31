package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"
)

type jsonReport struct {
	WorkflowsChecked int       `json:"workflows_checked"`
	CallerJobs       int       `json:"caller_jobs"`
	Findings         []finding `json:"findings"`
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, runner commandRunner) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)

	strict := fs.Bool("strict", false, "Exit non-zero on warnings as well as errors")
	checkGitHub := fs.Bool("check-github", false, "Also inspect GitHub Environments and secret scopes via read-only gh api")
	repo := fs.String("repo", "", "GitHub repository in owner/repo format for --check-github (defaults to origin remote)")
	format := fs.String("format", "text", "Output format: text or json")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: doctor [--strict] [--check-github] [--repo owner/repo] [--format text|json] [path]\n\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "Error: expected at most one repository path argument")
		fs.Usage()
		return 2
	}

	if *format != "text" && *format != "json" {
		fmt.Fprintf(stderr, "Error: unsupported --format %q (expected text or json)\n", *format)
		return 2
	}

	repoRoot := "."
	if fs.NArg() == 1 {
		repoRoot = fs.Arg(0)
	}

	result, err := scanRepo(repoRoot)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	if *checkGitHub {
		targetRepo := *repo
		if targetRepo == "" {
			detected, err := detectGitHubRepo(ctx, runner, repoRoot)
			if err != nil {
				fmt.Fprintf(stderr, "Error: %v\n", err)
				return 1
			}
			targetRepo = detected
		}

		ghFindings, err := checkGitHubState(ctx, runner, targetRepo, result.EnvUsages)
		if err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
		result.Findings = append(result.Findings, ghFindings...)
		sortFindings(result.Findings)
	}

	if err := writeReport(stdout, *format, result); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	hasError := false
	hasWarn := false
	for _, f := range result.Findings {
		switch f.Severity {
		case severityError:
			hasError = true
		case severityWarn:
			hasWarn = true
		}
	}
	if hasError || (*strict && hasWarn) {
		return 1
	}
	return 0
}

func writeReport(w io.Writer, format string, result *scanResult) error {
	if format == "json" {
		findings := result.Findings
		if findings == nil {
			findings = []finding{}
		}
		data, err := json.Marshal(jsonReport{
			WorkflowsChecked: result.WorkflowsChecked,
			CallerJobs:       result.CallerJobs,
			Findings:         findings,
		})
		if err != nil {
			return fmt.Errorf("encode json report: %w", err)
		}
		_, err = fmt.Fprintf(w, "%s\n", data)
		return err
	}

	var errCount, warnCount, infoCount int
	for _, f := range result.Findings {
		switch f.Severity {
		case severityError:
			errCount++
		case severityWarn:
			warnCount++
		case severityInfo:
			infoCount++
		}

		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		if f.Job != "" {
			fmt.Fprintf(w, "[%s] %s %s (job %s): %s\n", f.Severity, f.Rule, loc, f.Job, f.Message)
		} else {
			fmt.Fprintf(w, "[%s] %s %s: %s\n", f.Severity, f.Rule, loc, f.Message)
		}
		if f.Hint != "" {
			fmt.Fprintf(w, "  hint: %s\n", f.Hint)
		}
	}

	fmt.Fprintf(w, "Checked %d workflow(s), %d reusable job(s): %d error(s), %d warning(s), %d info\n",
		result.WorkflowsChecked, result.CallerJobs, errCount, warnCount, infoCount)
	return nil
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr, defaultCommandRunner))
}
