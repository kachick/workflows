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

Discover dependent repositories from GitHub without relying on local clones, create isolated worktrees per revision, and run `doctor` + `ghadiag` + `dprint` in parallel with `cmd/rollout` and `git x repos`:

```console
# 1. Define a revision-tagged worktree name and build helpers once
SHORT_REV="$(git rev-parse --short HEAD)"
WT_NAME="apply-workflows-${SHORT_REV}"
TMP_DIR="$(mktemp --directory)"
trap 'rm -rf "${TMP_DIR}"' EXIT
go build -o "${TMP_DIR}/doctor" ./pkgs/doctor
go build -o "${TMP_DIR}/rollout" ./cmd/rollout

# 2. List active public repositories referencing kachick/workflows
#    (pass --visibility private or --visibility all for private repositories;
#     keep targets.json in TMP_DIR outside git repositories)
"${TMP_DIR}/rollout" discover --owner kachick --include-self > "${TMP_DIR}/targets.json"

# 3. Fetch remotes and create isolated worktrees without touching main
git x repos wt add --config "${TMP_DIR}/targets.json" --name "${WT_NAME}" --jobs 8

# 4. Audit every repository in parallel (doctor + ghadiag)
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --jobs 8 --json -- \
  "${TMP_DIR}/rollout" verify --doctor-bin "${TMP_DIR}/doctor" --format json .

# 5. After editing flagged workflows, verify changed files and inspect status
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --dirty --jobs 8 -- \
  "${TMP_DIR}/rollout" verify --doctor-bin "${TMP_DIR}/doctor" --changed-only .

# 6. Select worktrees with commits ahead of origin/HEAD, push branches, and open PRs
#    (explicit --title and --body-file avoid interactive prompts and commit trailers)
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --jobs 8 --json -- \
  git rev-list --count origin/HEAD..HEAD \
  | jq '{repos: [.[] | select(.exitCode == 0 and ((.stdout | gsub("\\s+"; "") | tonumber) > 0)) | .repo]}' \
  > "${TMP_DIR}/ahead.json"
git x repos exec --config "${TMP_DIR}/ahead.json" --worktree "${WT_NAME}" --jobs 8 -- \
  git log --oneline origin/HEAD..HEAD
cat <<EOF > "${TMP_DIR}/pr-body.md"
Sync caller workflows with kachick/workflows@${SHORT_REV}.

Verified with doctor and ghadiag.
EOF
git x repos exec --config "${TMP_DIR}/ahead.json" --worktree "${WT_NAME}" --jobs 4 -- \
  git push --set-upstream origin "${WT_NAME}"
git x repos exec --config "${TMP_DIR}/ahead.json" --worktree "${WT_NAME}" --jobs 4 -- \
  gh pr create --head "${WT_NAME}" --title "Sync reusable workflows (${SHORT_REV})" --body-file "${TMP_DIR}/pr-body.md"
```

See [`.agents/skills/rollout-workflows/SKILL.md`](../../.agents/skills/rollout-workflows/SKILL.md) for the full agent rollout procedure.

## Rules

| Rule                                  | Severity | Target                         | Meaning                                                                    |
| :------------------------------------ | :------- | :----------------------------- | :------------------------------------------------------------------------- |
| `dangerous-trigger`                   | `error`  | all callers                    | Rejects `pull_request_target` and `workflow_run` triggers                  |
| `unknown-reusable-workflow`           | `error`  | all callers                    | Flags references to nonexistent `reusable-*.yml` files                     |
| `automerge-missing-read-permissions`  | `error`  | `automerge`                    | Requires `pull-requests`, `checks`, and `statuses` read permissions        |
| `automerge-llm-veto-missing-secret`   | `error`  | `automerge`                    | Requires `secrets.GEMINI_API_KEY` when `with.llm-veto: true`               |
| `automerge-missing-environment`       | `warn`   | `automerge`                    | Recommends scoping secrets via a `main`-only GitHub Environment            |
| `automerge-pull-request-trigger`      | `warn`   | `automerge`                    | Warns against running `automerge` on `pull_request` events                 |
| `betterleaks-removed-version-input`   | `error`  | `betterleaks`                  | Flags removed `with.betterleaks-version` input after Nix v2 migration      |
| `betterleaks-legacy-allowlist`        | `error`  | `betterleaks`                  | Flags removed v1 `[allowlist]` syntax in `.betterleaks.toml`               |
| `betterleaks-missing-config-path`     | `warn`   | `betterleaks`                  | Warns when `.betterleaks.toml` exists without explicit `with.config-path`  |
| `betterleaks-missing-ignore-file`     | `warn`   | `betterleaks`                  | Warns when `.betterleaksignore` exists without explicit `with.ignore-file` |
| `bump-missing-environment`            | `warn`   | `bump-flake-lock`              | Recommends scoping `APP_PRIVATE_KEY` via a `main`-only GitHub Environment  |
| `bump-missing-fail-on-go-sum-change`  | `warn`   | `bump-flake-lock`              | Recommends `fail-on-go-sum-change: true` when `go.sum` exists in the repo  |
| `missing-concurrency`                 | `warn`   | `automerge`, `bump-flake-lock` | Recommends a `concurrency` group to avoid overlapping runs                 |
| `schedule-missing-timezone`           | `info`   | `automerge`, `bump-flake-lock` | Recommends an explicit `timezone` on `on.schedule` entries                 |
| `github-environment-missing`          | `error`  | `--check-github`               | Referenced `with.environment` does not exist on GitHub                     |
| `github-environment-no-branch-policy` | `warn`   | `--check-github`               | Environment has no deployment branch policy                                |
| `github-environment-secret-missing`   | `error`  | `--check-github`               | Secret referenced by the job is missing from the environment               |
| `github-repo-secret-leftover`         | `warn`   | `--check-github`               | Secret still exists at repository scope after moving to an environment     |
