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

### 7. Hand Off Push Commands and Post-Merge Cleanup

Never push automatically as an agent. Provide the user with review and push
commands targeting `${WT_NAME}` (and avoid bulk-deleting worktrees; let
`git x delete-merged-branches --pr` clean up merged branches safely afterward):

```console
# Inspect commits ahead of origin/main across the named worktrees
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --jobs 8 -- \
  git log --oneline origin/main..HEAD

# Push directly to origin/main from each named worktree (unchanged repos stay up-to-date)
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --jobs 4 -- \
  git push origin HEAD:main

# Or push each named branch for pull request review
git x repos exec --config "${TMP_DIR}/targets.json" --worktree "${WT_NAME}" --jobs 4 -- \
  git push -u origin "${WT_NAME}"
```
