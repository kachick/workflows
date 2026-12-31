package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type doctorFinding struct {
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	File     string `json:"file"`
	Line     int    `json:"line,omitzero"`
	Job      string `json:"job,omitzero"`
	Message  string `json:"message"`
	Hint     string `json:"hint,omitzero"`
}

type doctorReport struct {
	WorkflowsChecked int             `json:"workflows_checked"`
	CallerJobs       int             `json:"caller_jobs"`
	Findings         []doctorFinding `json:"findings"`
}

type ghadiagDiagnostic struct {
	FilePath string `json:"filePath"`
	Message  string `json:"message"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Severity string `json:"severity"`
	Code     string `json:"code,omitzero"`
}

type ghadiagFileResult struct {
	FilePath    string              `json:"filePath"`
	IsValid     bool                `json:"isValid"`
	Diagnostics []ghadiagDiagnostic `json:"diagnostics"`
}

type verifyReport struct {
	RepoRoot             string              `json:"repo_root"`
	OK                   bool                `json:"ok"`
	ChangedWorkflowFiles []string            `json:"changed_workflow_files"`
	DoctorFindings       []doctorFinding     `json:"doctor_findings"`
	DoctorErrors         int                 `json:"doctor_errors"`
	DoctorWarnings       int                 `json:"doctor_warnings"`
	GhadiagErrors        []ghadiagDiagnostic `json:"ghadiag_errors"`
	GhadiagOtherErrors   []ghadiagDiagnostic `json:"ghadiag_other_errors"`
	DprintChecked        bool                `json:"dprint_checked,omitzero"`
	DprintError          string              `json:"dprint_error,omitzero"`
	TaskCheckRan         bool                `json:"task_check_ran,omitzero"`
	TaskCheckError       string              `json:"task_check_error,omitzero"`
}

type verifyOptions struct {
	doctorBin    string
	ghadiagBin   string
	dprintBin    string
	target       string
	changedOnly  bool
	checkGitHub  bool
	strictDoctor bool
	offline      bool
	runTaskCheck bool
	format       string
}

func runVerify(ctx context.Context, args []string, stdout, stderr io.Writer, runner commandRunner) int {
	fs := flag.NewFlagSet("rollout verify", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts verifyOptions
	fs.StringVar(&opts.doctorBin, "doctor-bin", "doctor", "Path to doctor executable")
	fs.StringVar(&opts.ghadiagBin, "ghadiag-bin", "ghadiag", "Path to ghadiag executable")
	fs.StringVar(&opts.dprintBin, "dprint-bin", "dprint", "Path to dprint executable")
	fs.StringVar(&opts.target, "target", "kachick/workflows", "Workflow repository slug used to identify caller workflows")
	fs.BoolVar(&opts.changedOnly, "changed-only", false, "Gate ghadiag and dprint strictly on changed workflow files")
	fs.BoolVar(&opts.checkGitHub, "check-github", false, "Pass --check-github to doctor")
	fs.BoolVar(&opts.strictDoctor, "strict-doctor", false, "Fail on doctor warnings as well as errors")
	fs.BoolVar(&opts.offline, "offline", false, "Pass --offline to ghadiag")
	fs.BoolVar(&opts.runTaskCheck, "run-task-check", false, "Run `nix develop --command task check` when Taskfile.yml exists")
	fs.StringVar(&opts.format, "format", "text", "Output format: text or json")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: rollout verify [options] [repo_path]\n\n")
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
	if opts.format != "text" && opts.format != "json" {
		fmt.Fprintf(stderr, "Error: unsupported --format %q (expected text or json)\n", opts.format)
		return 2
	}

	repoRoot := "."
	if fs.NArg() == 1 {
		repoRoot = fs.Arg(0)
	}

	report, err := verifyRepo(ctx, runner, repoRoot, opts)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	if err := writeVerifyReport(stdout, opts.format, report); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if !report.OK {
		return 1
	}
	return 0
}

func parseChangedWorkflowFiles(raw []byte) []string {
	var files []string
	tokens := bytes.Split(raw, []byte{0})
	for i := 0; i < len(tokens); i++ {
		tok := string(tokens[i])
		if len(tok) < 4 {
			continue
		}
		status := tok[:2]
		path := filepath.ToSlash(tok[3:])
		// In porcelain v1 -z, renames/copies emit an extra NUL-terminated source path right after the destination path.
		if status[0] == 'R' || status[0] == 'C' || status[1] == 'R' || status[1] == 'C' {
			i++
		}
		if status[0] == 'D' || status[1] == 'D' {
			continue
		}
		if isWorkflowYAML(path) {
			files = append(files, path)
		}
	}
	slices.Sort(files)
	files = slices.Compact(files)
	if files == nil {
		return []string{}
	}
	return files
}

func isWorkflowYAML(relPath string) bool {
	clean := filepath.ToSlash(filepath.Clean(relPath))
	if !strings.HasPrefix(clean, ".github/workflows/") {
		return false
	}
	return strings.HasSuffix(clean, ".yml") || strings.HasSuffix(clean, ".yaml")
}

func listCallerWorkflowFiles(repoRoot, target string) (map[string]bool, error) {
	wfDir := filepath.Join(repoRoot, ".github", "workflows")
	entries, err := os.ReadDir(wfDir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]bool{}, nil
		}
		return nil, err
	}

	callers := make(map[string]bool)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if (!strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml")) || strings.HasPrefix(name, "reusable-") {
			continue
		}
		rel := filepath.ToSlash(filepath.Join(".github", "workflows", name))
		data, err := os.ReadFile(filepath.Join(wfDir, name))
		if err != nil {
			return nil, err
		}
		text := string(data)
		if strings.Contains(text, target) || strings.Contains(text, "$/.github/workflows/reusable-") {
			callers[rel] = true
		}
	}
	return callers, nil
}

func hasDprintConfig(repoRoot string) bool {
	for _, name := range []string{"dprint.json", "dprint.jsonc", ".dprint.json", ".dprint.jsonc"} {
		info, err := os.Stat(filepath.Join(repoRoot, name))
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func hasTaskfile(repoRoot string) bool {
	for _, name := range []string{"Taskfile.yml", "Taskfile.yaml", "taskfile.yml", "taskfile.yaml"} {
		info, err := os.Stat(filepath.Join(repoRoot, name))
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func parseGhadiagErrors(raw []byte) ([]ghadiagDiagnostic, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []ghadiagDiagnostic{}, nil
	}
	var results []ghadiagFileResult
	if err := json.Unmarshal(trimmed, &results); err != nil {
		return nil, fmt.Errorf("decode ghadiag JSON: %w", err)
	}
	var errs []ghadiagDiagnostic
	for _, fileRes := range results {
		for _, diag := range fileRes.Diagnostics {
			if strings.EqualFold(diag.Severity, "error") {
				if diag.FilePath == "" {
					diag.FilePath = fileRes.FilePath
				}
				diag.FilePath = filepath.ToSlash(filepath.Clean(diag.FilePath))
				errs = append(errs, diag)
			}
		}
	}
	if errs == nil {
		return []ghadiagDiagnostic{}, nil
	}
	return errs, nil
}

func verifyRepo(ctx context.Context, runner commandRunner, repoRoot string, opts verifyOptions) (*verifyReport, error) {
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve repo root: %w", err)
	}

	report := &verifyReport{
		RepoRoot:             absRoot,
		ChangedWorkflowFiles: []string{},
		DoctorFindings:       []doctorFinding{},
		GhadiagErrors:        []ghadiagDiagnostic{},
		GhadiagOtherErrors:   []ghadiagDiagnostic{},
	}

	// 1. Run doctor.
	doctorArgs := []string{"--format", "json"}
	if opts.checkGitHub {
		doctorArgs = append(doctorArgs, "--check-github")
	}
	doctorArgs = append(doctorArgs, ".")

	docRes := runner(ctx, absRoot, opts.doctorBin, doctorArgs...)
	if len(bytes.TrimSpace(docRes.Stdout)) == 0 && docRes.Err != nil {
		msg := strings.TrimSpace(string(docRes.Stderr))
		if msg == "" {
			msg = docRes.Err.Error()
		}
		return nil, fmt.Errorf("run doctor: %s", msg)
	}
	var docReport doctorReport
	if err := json.Unmarshal(docRes.Stdout, &docReport); err != nil {
		return nil, fmt.Errorf("decode doctor JSON: %w (stderr: %s)", err, strings.TrimSpace(string(docRes.Stderr)))
	}
	if docReport.Findings != nil {
		report.DoctorFindings = docReport.Findings
	}
	for _, f := range report.DoctorFindings {
		switch f.Severity {
		case "error":
			report.DoctorErrors++
		case "warn":
			report.DoctorWarnings++
		}
	}

	// 2. Detect modified workflow YAML files.
	gitRes := runner(ctx, absRoot, "git", "status", "--porcelain=v1", "-z", "--", ".github/workflows")
	if gitRes.Err != nil {
		msg := strings.TrimSpace(string(gitRes.Stderr))
		if msg == "" {
			msg = gitRes.Err.Error()
		}
		return nil, fmt.Errorf("git status .github/workflows: %s", msg)
	}
	report.ChangedWorkflowFiles = parseChangedWorkflowFiles(gitRes.Stdout)

	// 3. Run ghadiag across the repository and split blocking errors vs unrelated errors.
	ghadiagArgs := []string{"--format", "json"}
	if opts.offline {
		ghadiagArgs = append(ghadiagArgs, "--offline")
	}
	ghadiagRes := runner(ctx, absRoot, opts.ghadiagBin, ghadiagArgs...)
	if len(bytes.TrimSpace(ghadiagRes.Stdout)) == 0 && ghadiagRes.Err != nil {
		msg := strings.TrimSpace(string(ghadiagRes.Stderr))
		if msg == "" {
			msg = ghadiagRes.Err.Error()
		}
		return nil, fmt.Errorf("run ghadiag: %s", msg)
	}
	allGhadiagErrs, err := parseGhadiagErrors(ghadiagRes.Stdout)
	if err != nil {
		return nil, fmt.Errorf("parse ghadiag output: %w (stderr: %s)", err, strings.TrimSpace(string(ghadiagRes.Stderr)))
	}

	var gateFiles map[string]bool
	if opts.changedOnly {
		gateFiles = make(map[string]bool, len(report.ChangedWorkflowFiles))
		for _, f := range report.ChangedWorkflowFiles {
			gateFiles[f] = true
		}
	} else {
		gateFiles, err = listCallerWorkflowFiles(absRoot, opts.target)
		if err != nil {
			return nil, fmt.Errorf("list caller workflows: %w", err)
		}
	}

	for _, diag := range allGhadiagErrs {
		if gateFiles[diag.FilePath] {
			report.GhadiagErrors = append(report.GhadiagErrors, diag)
		} else {
			report.GhadiagOtherErrors = append(report.GhadiagOtherErrors, diag)
		}
	}

	// 4. Run dprint check on changed workflow files when the repository uses dprint.
	if len(report.ChangedWorkflowFiles) > 0 && hasDprintConfig(absRoot) {
		report.DprintChecked = true
		dprintArgs := append([]string{"check", "--allow-no-files", "--"}, report.ChangedWorkflowFiles...)
		dpRes := runner(ctx, absRoot, opts.dprintBin, dprintArgs...)
		if dpRes.Err != nil {
			msg := strings.TrimSpace(string(dpRes.Stderr))
			if msg == "" {
				msg = strings.TrimSpace(string(dpRes.Stdout))
			}
			if msg == "" {
				msg = dpRes.Err.Error()
			}
			report.DprintError = msg
		}
	}

	// 5. Optionally run repo-specific task check.
	if opts.runTaskCheck && hasTaskfile(absRoot) {
		report.TaskCheckRan = true
		tcRes := runner(ctx, absRoot, "nix", "develop", "--command", "task", "check")
		if tcRes.Err != nil {
			msg := strings.TrimSpace(string(tcRes.Stderr))
			if msg == "" {
				msg = strings.TrimSpace(string(tcRes.Stdout))
			}
			if msg == "" {
				msg = tcRes.Err.Error()
			}
			report.TaskCheckError = msg
		}
	}

	report.OK = report.DoctorErrors == 0 &&
		(!opts.strictDoctor || report.DoctorWarnings == 0) &&
		len(report.GhadiagErrors) == 0 &&
		report.DprintError == "" &&
		report.TaskCheckError == ""

	return report, nil
}

func writeVerifyReport(w io.Writer, format string, report *verifyReport) error {
	if format == "json" {
		data, err := json.Marshal(report)
		if err != nil {
			return fmt.Errorf("encode verify JSON: %w", err)
		}
		_, err = fmt.Fprintf(w, "%s\n", data)
		return err
	}

	for _, f := range report.DoctorFindings {
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		fmt.Fprintf(w, "[doctor:%s] %s %s: %s\n", f.Severity, f.Rule, loc, f.Message)
	}
	for _, d := range report.GhadiagErrors {
		fmt.Fprintf(w, "[ghadiag:error] %s:%d:%d: %s\n", d.FilePath, d.Line, d.Column, d.Message)
	}
	for _, d := range report.GhadiagOtherErrors {
		fmt.Fprintf(w, "[ghadiag:other] %s:%d:%d: %s\n", d.FilePath, d.Line, d.Column, d.Message)
	}
	if report.DprintError != "" {
		fmt.Fprintf(w, "[dprint:error] %s\n", report.DprintError)
	}
	if report.TaskCheckError != "" {
		fmt.Fprintf(w, "[task-check:error] %s\n", report.TaskCheckError)
	}

	status := "OK"
	if !report.OK {
		status = "FAILED"
	}
	fmt.Fprintf(w, "Verify %s: doctor=%d error(s) %d warn(s), ghadiag=%d blocking error(s) (%d other), changed=%d\n",
		status, report.DoctorErrors, report.DoctorWarnings, len(report.GhadiagErrors), len(report.GhadiagOtherErrors), len(report.ChangedWorkflowFiles))
	return nil
}
