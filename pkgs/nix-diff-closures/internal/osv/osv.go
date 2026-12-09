package osv

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DefaultEndpoint is the public OSV batch query endpoint.
const DefaultEndpoint = "https://api.osv.dev/v1/querybatch"

// MaxBatchSize is the maximum number of queries allowed by OSV /v1/querybatch per request.
const MaxBatchSize = 1000

// DefaultBatchSize is the default chunk size for OSV batch queries.
//
// Why not MaxBatchSize (1000):
// Nix packages are queried without an ecosystem, so OSV searches across all ecosystems.
// Sending 1000 cross-ecosystem queries in one HTTP request often exceeds client timeouts
// on large nixpkgs updates. Smaller chunks keep each request fast and predictable.
const DefaultBatchSize = 100

// DefaultTimeout is the per-request HTTP timeout for OSV API calls.
//
// Why 90s:
// Paginated follow-up requests for large packages (such as linux) can still take
// tens of seconds on the OSV backend even when queried one package at a time.
const DefaultTimeout = 90 * time.Second

// DefaultMaxConcurrency caps simultaneous OSV API requests per QueryBatch call.
//
// Why 6:
// Running batch chunks and paginated follow-ups serially slows large updates
// to tens of minutes. A small fixed limit speeds up multi-chunk and before/after
// pagination without flooding the shared public OSV endpoint across repositories.
const DefaultMaxConcurrency = 6

const (
	defaultMaxRetries     = 3
	defaultRetryBaseDelay = 1 * time.Second
	maxPaginationRounds   = 100
)

// Package represents an updated or newly added package to query in OSV.
type Package struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Vulnerability represents an advisory ID returned by OSV.
type Vulnerability struct {
	ID       string `json:"id"`
	Modified string `json:"modified,omitempty"`
}

// PackageVulnerabilities represents an affected package and its detected vulnerabilities.
type PackageVulnerabilities struct {
	Package         Package
	Vulnerabilities []Vulnerability
}

type batchQueryRequest struct {
	Queries []queryItem `json:"queries"`
}

type queryItem struct {
	Package   packageItem `json:"package"`
	Version   string      `json:"version"`
	PageToken string      `json:"page_token,omitempty"`
}

type packageItem struct {
	Name string `json:"name"`
}

type batchQueryResponse struct {
	Results []queryResult `json:"results"`
}

type queryResult struct {
	Vulns         []Vulnerability `json:"vulns"`
	NextPageToken string          `json:"next_page_token,omitempty"`
}

// Client queries the OSV API.
type Client struct {
	Endpoint       string
	HTTPClient     *http.Client
	BatchSize      int
	MaxConcurrency int
	MaxRetries     int
	RetryBaseDelay time.Duration
}

// NewClient returns a new OSV API client.
func NewClient(endpoint string) *Client {
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	return &Client{
		Endpoint: endpoint,
		HTTPClient: &http.Client{
			Timeout: DefaultTimeout,
		},
		BatchSize:      DefaultBatchSize,
		MaxConcurrency: DefaultMaxConcurrency,
		MaxRetries:     defaultMaxRetries,
		RetryBaseDelay: defaultRetryBaseDelay,
	}
}

func isRetryableStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || (statusCode >= 500 && statusCode < 600)
}

func (c *Client) postBatchOnce(ctx context.Context, data []byte, queryCount int) ([]queryResult, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, false, fmt.Errorf("failed to create OSV request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		// Do not retry if the caller context itself was canceled or expired.
		retryable := ctx.Err() == nil
		return nil, retryable, fmt.Errorf("OSV request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, isRetryableStatus(resp.StatusCode), fmt.Errorf("OSV API returned status %d: %s", resp.StatusCode, string(body))
	}

	var res batchQueryResponse
	if err := json.UnmarshalRead(resp.Body, &res); err != nil {
		return nil, false, fmt.Errorf("failed to decode OSV response: %w", err)
	}

	if len(res.Results) != queryCount {
		return nil, false, fmt.Errorf("OSV response count mismatch: expected %d, got %d", queryCount, len(res.Results))
	}

	return res.Results, false, nil
}

func (c *Client) postBatch(ctx context.Context, queries []queryItem) ([]queryResult, error) {
	data, err := json.Marshal(batchQueryRequest{Queries: queries})
	if err != nil {
		return nil, fmt.Errorf("failed to encode OSV request: %w", err)
	}

	maxRetries := max(c.MaxRetries, 0)
	baseDelay := c.RetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultRetryBaseDelay
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			delay := baseDelay << (attempt - 1)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, fmt.Errorf("OSV request canceled during retry backoff: %w", ctx.Err())
			case <-timer.C:
			}
		}

		results, retryable, err := c.postBatchOnce(ctx, data, len(queries))
		if err == nil {
			return results, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
	}

	return nil, lastErr
}

// QueryBatch queries OSV for vulnerabilities affecting the specified packages,
// chunking requests to stay within OSV's batch limit and following next_page_token pagination.
func (c *Client) QueryBatch(ctx context.Context, pkgs []Package) ([]PackageVulnerabilities, error) {
	if len(pkgs) == 0 {
		return nil, nil
	}

	batchSize := c.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	} else if batchSize > MaxBatchSize {
		batchSize = MaxBatchSize
	}

	maxConcurrency := c.MaxConcurrency
	if maxConcurrency <= 0 {
		maxConcurrency = DefaultMaxConcurrency
	}

	queryCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, maxConcurrency)
	postBatchWithLimit := func(queries []queryItem) ([]queryResult, error) {
		if err := queryCtx.Err(); err != nil {
			return nil, err
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-queryCtx.Done():
			return nil, queryCtx.Err()
		}
		return c.postBatch(queryCtx, queries)
	}

	var firstErr error
	var errOnce sync.Once
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	collected := make([][]Vulnerability, len(pkgs))
	nextTokens := make([]string, len(pkgs))

	// Round 0: query initial chunks concurrently under the semaphore limit.
	var wg sync.WaitGroup
	for start := 0; start < len(pkgs); start += batchSize {
		end := min(start+batchSize, len(pkgs))
		wg.Go(func() {
			queries := make([]queryItem, end-start)
			for i := range queries {
				p := pkgs[start+i]
				queries[i] = queryItem{
					Package: packageItem{Name: p.Name},
					Version: p.Version,
				}
			}

			results, err := postBatchWithLimit(queries)
			if err != nil {
				recordErr(err)
				return
			}

			for i, r := range results {
				idx := start + i
				collected[idx] = append(collected[idx], r.Vulns...)
				nextTokens[idx] = r.NextPageToken
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	// Follow-up pagination: query each remaining package independently (1 query per request).
	//
	// Why not batch multiple paginated queries together:
	// OSV caps a /v1/querybatch response at 3,000 vulnerabilities total and 1,000 per query.
	// Sharing a follow-up batch between heavy queries (such as before/after versions of linux)
	// adds per-request latency and forces faster packages to wait on slower ones.
	for idx, token := range nextTokens {
		if token == "" {
			continue
		}
		wg.Go(func() {
			p := pkgs[idx]
			for round := 1; token != ""; round++ {
				if round >= maxPaginationRounds {
					recordErr(fmt.Errorf("OSV pagination exceeded %d rounds", maxPaginationRounds))
					return
				}

				results, err := postBatchWithLimit([]queryItem{{
					Package:   packageItem{Name: p.Name},
					Version:   p.Version,
					PageToken: token,
				}})
				if err != nil {
					recordErr(err)
					return
				}

				collected[idx] = append(collected[idx], results[0].Vulns...)
				token = results[0].NextPageToken
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	var affected []PackageVulnerabilities
	for i, vulns := range collected {
		filtered := FilterAllowedAdvisories(vulns)
		if len(filtered) > 0 {
			affected = append(affected, PackageVulnerabilities{
				Package:         pkgs[i],
				Vulnerabilities: filtered,
			})
		}
	}

	return affected, nil
}

// allowedAdvisoryPrefixes defines advisory ID prefixes that are trusted for Nix derivations.
//
// Why opt-in instead of opt-out:
// At first glance, opt-in looks risky because it drops unfamiliar advisory feeds.
// However, an opt-out blacklist is impossible to maintain and fails in practice for Nix:
//  1. Linux distro feeds (Debian, Ubuntu, Red Hat, Echo, Mageia, openEuler, etc.)
//     use package versions with distro-specific epochs and revisions (for example, dpkg "2:1.6.2-...").
//     Nix evaluates upstream source tarballs (epoch 0).
//     OSV evaluates distro feeds using dpkg/rpm rules, so modern upstream packages (like libx11 1.8.14)
//     falsely match decade-old fixed vulnerabilities (epoch 0 < epoch 2).
//     OSV continually adds new distro feeds (ECHO, BELL, ROOT-OS, CLSA, ALSA), making blacklists futile.
//  2. OSV batch queries search by package name alone without an ecosystem.
//     Nix packages frequently collide with unrelated packages in other ecosystems.
//     For example, GNU gcc matched RUSTSEC-2025-0121 (an obsolete crates.io crate named "gcc"),
//     and pcre2 matched PYSEC (a Python package named "pcre2").
//
// Until OSV supports a first-class Nix/NixOS ecosystem or ecosystem-constrained batch queries,
// only generic and ecosystem-audited feeds (GHSA, CVE, OSV) are allowed.
// Real-world package vulnerabilities (such as Electron and pnpm CVEs/advisories) arrive via GHSA and CVE.
var allowedAdvisoryPrefixes = []string{
	"GHSA-",
	"CVE-",
	"OSV-",
}

// IsAllowedAdvisoryID reports whether the advisory ID comes from a trusted general advisory database.
func IsAllowedAdvisoryID(id string) bool {
	upper := strings.ToUpper(id)
	for _, prefix := range allowedAdvisoryPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// FilterAllowedAdvisories returns a new slice retaining only advisories with allowed prefixes.
func FilterAllowedAdvisories(vulns []Vulnerability) []Vulnerability {
	if len(vulns) == 0 {
		return nil
	}
	filtered := make([]Vulnerability, 0, len(vulns))
	for _, v := range vulns {
		if IsAllowedAdvisoryID(v.ID) {
			filtered = append(filtered, v)
		}
	}
	return filtered
}
