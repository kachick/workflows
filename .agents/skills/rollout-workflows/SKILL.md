---
name: rollout-workflows
description: >-
  Roll out recent kachick/workflows changes across dependent caller repositories
  using git x repos worktrees, doctor, and ghadiag. Activate when asked to apply,
  sync, or roll out kachick/workflows updates across dependent repositories.
---

# Roll Out `kachick/workflows` Changes

Apply recent workflow updates across all dependent repositories with low token
cost and isolated clean-bare worktrees.

## Steps

### 1. Define the Worktree Name and Build Binaries

Run from the `kachick/workflows` repository root inside its devshell (which
provides `ghadiag`, `dprint`, and `go`):

```console
SHORT_REV="$(git rev-parse --short HEAD)"
WT_NAME="apply-workflows-${SHORT_REV}"
TMP_DIR="$(mktemp --directory)"
trap 'rm -rf "${TMP_DIR}"' EXIT

go build -o "${TMP_DIR}/doctor" ./pkgs/doctor
go build -o "${TMP_DIR}/rollout" ./cmd/rollout
```

### 2. Discover Dependent Repositories and Create Worktrees

Discover callers directly from GitHub (never rely on local clones).
`rollout discover` excludes archived and forked repositories and defaults to
`--visibility public` so private repository names never leak into public work.
Pass `--visibility private` (or `--visibility all`) only when explicitly asked
to roll out to private repositories.

Always keep `targets.json` and `audit.json` inside `${TMP_DIR}` outside every
git repository, and never write private repository names into any public
repository file or commit message:

```console
# Default: public repositories owned by kachick
"${TMP_DIR}/rollout" discover --owner kachick --include-self > "${TMP_DIR}/targets.json"
# For private repositories when explicitly requested:
# "${TMP_DIR}/rollout" discover --owner kachick --visibility private > "${TMP_DIR}/targets.json"

git x repos wt add --config "${TMP_DIR}/targets.json" --name "${WT_NAME}" --jobs 8
```

### 3. Audit All Targets in Parallel

Run `rollout verify` (`doctor` + `ghadiag`) across all `${WT_NAME}` worktrees:

```console
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --jobs 8 --json -- \
  "${TMP_DIR}/rollout" verify --doctor-bin "${TMP_DIR}/doctor" --format json . \
  > "${TMP_DIR}/audit.json"
```

### 4. Edit Only Flagged Workflow Files

- Read and edit only the flagged `.github/workflows/*.yml` files inside each
  `${WT_NAME}` worktree. Skip clean repositories completely.
- Do not add `with.environment` unless the target GitHub Environment already
  exists and holds the required secrets (verify with `doctor --check-github` or
  GitHub GraphQL first; skip private repositories on GitHub Free).
- Preserve existing comments, custom `concurrency` rules, `selfup` markers, and
  schedule intent when adjusting `timezone` or inputs.

### 5. Verify Modified Worktrees

Gate every modified worktree with `doctor`, `ghadiag` (strictly on changed
files, surfacing unrelated file errors separately), and `dprint check`:

```console
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --dirty --jobs 8 -- \
  "${TMP_DIR}/rollout" verify --doctor-bin "${TMP_DIR}/doctor" --changed-only .
```

For repositories with custom workflow linters (such as `dotfiles`) or
non-workflow changes, also pass `--run-task-check` or run the repository's own
`task check` / `task lint`.

### 6. Commit Modified Worktrees Locally

Stage and commit only dirty `${WT_NAME}` worktrees (never push automatically):

```console
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --dirty --jobs 8 -- \
  git status --short
```

Commit with `--no-gpg-sign` and accurate commit messages (split repositories
whose changes differ, such as `betterleaks` vs `automerge`-only updates).

### 7. Hand Off PR Creation Commands and Post-Merge Cleanup

Never push or create pull requests automatically as an agent, and never push
directly to `main` in rollout examples. Hand off non-interactive `gh pr create`
commands targeting only `${WT_NAME}` worktrees with commits ahead of
`origin/HEAD`. Always pass explicit `--title` and `--body-file` (never `--fill`)
so commit trailers such as `Assisted-by:` do not appear in PR descriptions.

Avoid bulk-deleting worktrees; after pull requests merge, let
`git x delete-merged-branches --pr` clean up merged branches safely:

```console
# Select only named worktrees with commits ahead of origin/HEAD
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --jobs 8 --json -- \
  git rev-list --count origin/HEAD..HEAD \
  | jq '{repos: [.[] | select(.exitCode == 0 and ((.stdout | gsub("\\s+"; "") | tonumber) > 0)) | .repo]}' \
  > "${TMP_DIR}/ahead.json"

# Inspect commits before pushing
git x repos exec --config "${TMP_DIR}/ahead.json" --worktree "${WT_NAME}" --jobs 8 -- \
  git log --oneline origin/HEAD..HEAD

# Write a clean PR description without commit trailers
cat <<EOF > "${TMP_DIR}/pr-body.md"
Sync caller workflows with kachick/workflows@${SHORT_REV}.

Verified with doctor and ghadiag.
EOF

# Push branches and open pull requests non-interactively
git x repos exec --config "${TMP_DIR}/ahead.json" --worktree "${WT_NAME}" --jobs 4 -- \
  git push --set-upstream origin "${WT_NAME}"
git x repos exec --config "${TMP_DIR}/ahead.json" --worktree "${WT_NAME}" --jobs 4 -- \
  gh pr create --head "${WT_NAME}" --title "Sync reusable workflows (${SHORT_REV})" --body-file "${TMP_DIR}/pr-body.md"
```
