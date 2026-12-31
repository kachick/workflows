package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type commandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return nil, fmt.Errorf("run %s: %w", name, err)
		}
		return nil, fmt.Errorf("run %s: %w (%s)", name, err, msg)
	}
	return stdout.Bytes(), nil
}

var githubRemotePattern = regexp.MustCompile(`^(?:https://github\.com/|ssh://git@github\.com/|git@github\.com:)([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

func validateRepoSlug(repo string) error {
	if repo == "" || strings.HasPrefix(repo, "-") || strings.ContainsAny(repo, " \t\r\n") {
		return fmt.Errorf("invalid repository %q (expected owner/repo)", repo)
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || strings.HasPrefix(owner, ".") || strings.HasPrefix(name, ".") {
		return fmt.Errorf("invalid repository %q (expected owner/repo)", repo)
	}
	return nil
}

func detectGitHubRepo(ctx context.Context, runner commandRunner, repoRoot string) (string, error) {
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", fmt.Errorf("resolve repository path: %w", err)
	}
	out, err := runner(ctx, "git", "-C", absRoot, "remote", "get-url", "origin")
	if err != nil {
		return "", fmt.Errorf("detect git origin remote: %w", err)
	}
	remoteURL := strings.TrimSpace(string(out))
	matches := githubRemotePattern.FindStringSubmatch(remoteURL)
	if len(matches) < 2 {
		return "", fmt.Errorf("origin remote %q is not a github.com repository (pass --repo owner/repo)", remoteURL)
	}
	repo := matches[1]
	if err := validateRepoSlug(repo); err != nil {
		return "", err
	}
	return repo, nil
}

type ghEnvironmentsResponse struct {
	Environments []struct {
		Name                   string `json:"name"`
		DeploymentBranchPolicy *struct {
			ProtectedBranches    bool `json:"protected_branches"`
			CustomBranchPolicies bool `json:"custom_branch_policies"`
		} `json:"deployment_branch_policy"`
	} `json:"environments"`
}

type ghSecretsResponse struct {
	Secrets []struct {
		Name string `json:"name"`
	} `json:"secrets"`
}

func ghAPIGet(ctx context.Context, runner commandRunner, endpoint string) ([]byte, error) {
	return runner(ctx, "gh", "api", "-X", "GET", endpoint)
}

func checkGitHubState(ctx context.Context, runner commandRunner, repo string, usages []envUsage) ([]finding, error) {
	if len(usages) == 0 {
		return nil, nil
	}
	if err := validateRepoSlug(repo); err != nil {
		return nil, err
	}
	owner, name, _ := strings.Cut(repo, "/")
	basePath := fmt.Sprintf("repos/%s/%s", url.PathEscape(owner), url.PathEscape(name))

	envBytes, err := ghAPIGet(ctx, runner, basePath+"/environments")
	if err != nil {
		return nil, fmt.Errorf("fetch GitHub environments for %s: %w", repo, err)
	}
	var envResp ghEnvironmentsResponse
	if err := json.Unmarshal(envBytes, &envResp); err != nil {
		return nil, fmt.Errorf("decode GitHub environments: %w", err)
	}

	type envMeta struct {
		hasBranchPolicy bool
	}
	envs := make(map[string]envMeta, len(envResp.Environments))
	for _, e := range envResp.Environments {
		hasPolicy := e.DeploymentBranchPolicy != nil &&
			(e.DeploymentBranchPolicy.ProtectedBranches || e.DeploymentBranchPolicy.CustomBranchPolicies)
		envs[e.Name] = envMeta{hasBranchPolicy: hasPolicy}
	}

	repoSecretBytes, err := ghAPIGet(ctx, runner, basePath+"/actions/secrets")
	if err != nil {
		return nil, fmt.Errorf("fetch repository secrets for %s: %w", repo, err)
	}
	var repoSecretResp ghSecretsResponse
	if err := json.Unmarshal(repoSecretBytes, &repoSecretResp); err != nil {
		return nil, fmt.Errorf("decode repository secrets: %w", err)
	}
	repoSecrets := make(map[string]bool, len(repoSecretResp.Secrets))
	for _, s := range repoSecretResp.Secrets {
		repoSecrets[s.Name] = true
	}

	envSecretsCache := make(map[string]map[string]bool)
	var findings []finding

	for _, usage := range usages {
		meta, exists := envs[usage.Environment]
		if !exists {
			findings = append(findings, finding{
				Rule:     "github-environment-missing",
				Severity: severityError,
				File:     usage.File,
				Line:     usage.Line,
				Job:      usage.Job,
				Message:  fmt.Sprintf("GitHub Environment %q does not exist in %s", usage.Environment, repo),
				Hint:     fmt.Sprintf("Create environment %q with a main-only deployment branch policy; otherwise GitHub auto-creates an unprotected environment on run.", usage.Environment),
			})
			continue
		}

		if !meta.hasBranchPolicy {
			findings = append(findings, finding{
				Rule:     "github-environment-no-branch-policy",
				Severity: severityWarn,
				File:     usage.File,
				Line:     usage.Line,
				Job:      usage.Job,
				Message:  fmt.Sprintf("GitHub Environment %q in %s has no deployment branch policy", usage.Environment, repo),
				Hint:     "Restrict deployment branches to `main` (or protected branches) so non-main branches cannot access its secrets.",
			})
		}

		if len(usage.SecretRefs) == 0 {
			continue
		}

		envSecrets, cached := envSecretsCache[usage.Environment]
		if !cached {
			endpoint := fmt.Sprintf("%s/environments/%s/secrets", basePath, url.PathEscape(usage.Environment))
			secBytes, err := ghAPIGet(ctx, runner, endpoint)
			if err != nil {
				return nil, fmt.Errorf("fetch environment secrets for %s/%s: %w", repo, usage.Environment, err)
			}
			var secResp ghSecretsResponse
			if err := json.Unmarshal(secBytes, &secResp); err != nil {
				return nil, fmt.Errorf("decode environment secrets for %s: %w", usage.Environment, err)
			}
			envSecrets = make(map[string]bool, len(secResp.Secrets))
			for _, s := range secResp.Secrets {
				envSecrets[s.Name] = true
			}
			envSecretsCache[usage.Environment] = envSecrets
		}

		for _, secretName := range usage.SecretRefs {
			if !envSecrets[secretName] {
				findings = append(findings, finding{
					Rule:     "github-environment-secret-missing",
					Severity: severityError,
					File:     usage.File,
					Line:     usage.Line,
					Job:      usage.Job,
					Message:  fmt.Sprintf("secret %q is not defined in GitHub Environment %q", secretName, usage.Environment),
					Hint:     fmt.Sprintf("Add %q to environment %q secrets so the job does not rely on repository-scoped secrets.", secretName, usage.Environment),
				})
			}
			if repoSecrets[secretName] {
				findings = append(findings, finding{
					Rule:     "github-repo-secret-leftover",
					Severity: severityWarn,
					File:     usage.File,
					Line:     usage.Line,
					Job:      usage.Job,
					Message:  fmt.Sprintf("secret %q is still defined at repository level in %s", secretName, repo),
					Hint:     fmt.Sprintf("Remove %q from repository secrets after confirming it works in environment %q.", secretName, usage.Environment),
				})
			}
		}
	}

	return findings, nil
}
