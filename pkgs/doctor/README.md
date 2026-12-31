# doctor

Check caller repositories against `kachick/workflows` best practices and recent workflow recommendations.

## Motivation

`ghadiag` catches broken syntax, missing required inputs, and permission mismatches, but optional improvements (such as scoping bot secrets with `with.environment`, setting `fail-on-go-sum-change: true`, or adding schedule timezones) stay silent unless callers inspect recent commits in `kachick/workflows`.

`doctor` encodes those recommendations as rules in one CLI so humans and agents can check any caller repository with a single command instead of reading commit history.

## Usage

Run offline static checks against a caller repository:

```console
nix run github:kachick/workflows#doctor -- .
```

Include read-only GitHub API checks (verifies that referenced environments exist, have deployment branch policies, define referenced secrets, and have no leftover repository secrets):

```console
nix run github:kachick/workflows#doctor -- --check-github .
```

Exit non-zero on warnings as well as errors (or output JSON):

```console
nix run github:kachick/workflows#doctor -- --strict --format json .
```

## Multi-Repository Rollout

Discover dependent repositories from GitHub without relying on local clones, sync them in parallel, and run one built `doctor` binary across all targets with `git x repos`:

```console
# 1. List active repositories referencing kachick/workflows
gh api graphql -f query='{ viewer { repositories(first: 100, affiliations: [OWNER], isArchived: false, isFork: false) { nodes { nameWithOwner workflows: object(expression: "HEAD:.github/workflows") { ... on Tree { entries { name object { ... on Blob { text } } } } } } } } }' \
  --jq '{repos: ([.data.viewer.repositories.nodes[] | select(.workflows != null) | select([.workflows.entries[] | (.object.text // "") | contains("kachick/workflows")] | any) | .nameWithOwner] + ["kachick/workflows"] | unique)}' \
  > targets.json

# 2. Clone missing repositories and fast-forward clean default branches
git x repos sync --config targets.json --jobs 8

# 3. Build doctor once and check every repository in parallel
doctor_bin="$(nix build --no-link --print-out-paths .#doctor)/bin/doctor"
git x repos exec --config targets.json --jobs 8 --json -- "${doctor_bin}" --format json .

# 4. After editing flagged workflows, verify and commit only modified repositories
git x repos exec --config targets.json --dirty --jobs 8 -- git status --short
```

## Rules

| Rule                                  | Severity | Target                         | Meaning                                                                   |
| :------------------------------------ | :------- | :----------------------------- | :------------------------------------------------------------------------ |
| `dangerous-trigger`                   | `error`  | all callers                    | Rejects `pull_request_target` and `workflow_run` triggers                 |
| `unknown-reusable-workflow`           | `error`  | all callers                    | Flags references to nonexistent `reusable-*.yml` files                    |
| `automerge-missing-read-permissions`  | `error`  | `automerge`                    | Requires `pull-requests`, `checks`, and `statuses` read permissions       |
| `automerge-llm-veto-missing-secret`   | `error`  | `automerge`                    | Requires `secrets.GEMINI_API_KEY` when `with.llm-veto: true`              |
| `automerge-missing-environment`       | `warn`   | `automerge`                    | Recommends scoping secrets via a `main`-only GitHub Environment           |
| `automerge-pull-request-trigger`      | `warn`   | `automerge`                    | Warns against running `automerge` on `pull_request` events                |
| `betterleaks-removed-version-input`   | `error`  | `betterleaks`                  | Flags removed `with.betterleaks-version` input after Nix v2 migration     |
| `bump-missing-environment`            | `warn`   | `bump-flake-lock`              | Recommends scoping `APP_PRIVATE_KEY` via a `main`-only GitHub Environment |
| `bump-missing-fail-on-go-sum-change`  | `warn`   | `bump-flake-lock`              | Recommends `fail-on-go-sum-change: true` when `go.sum` exists in the repo |
| `missing-concurrency`                 | `warn`   | `automerge`, `bump-flake-lock` | Recommends a `concurrency` group to avoid overlapping runs                |
| `schedule-missing-timezone`           | `info`   | `automerge`, `bump-flake-lock` | Recommends an explicit `timezone` on `on.schedule` entries                |
| `github-environment-missing`          | `error`  | `--check-github`               | Referenced `with.environment` does not exist on GitHub                    |
| `github-environment-no-branch-policy` | `warn`   | `--check-github`               | Environment has no deployment branch policy                               |
| `github-environment-secret-missing`   | `error`  | `--check-github`               | Secret referenced by the job is missing from the environment              |
| `github-repo-secret-leftover`         | `warn`   | `--check-github`               | Secret still exists at repository scope after moving to an environment    |
