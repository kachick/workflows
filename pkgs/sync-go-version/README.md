# sync-go-version

Update `go.mod` and `go.work` directives to match the `go` binary on `PATH`.

This tool does not bundle Go and does not guess which flake output provides it.
Callers select the Go toolchain explicitly (for example via `nix develop`) so `go.mod` and `go.work` follow the caller's `flake.lock`.

## Flow

```mermaid
flowchart TD
  Start["sync-go-version <dir>..."]
  Version["Run go version (GOTOOLCHAIN=local)"]
  Validate["Check each directory has go.mod or go.work"]
  UpdateMod["Run go get go@<version> in go.mod dirs"]
  SyncWork["Run go work use in go.work dirs"]

  Start --> Version --> Validate --> UpdateMod --> SyncWork
```

## Usage

### With `reusable-bump-flake-lock.yml`

`reusable-bump-flake-lock.yml` exports `WORKFLOWS_FLAKE_REF` (pinned to the workflow commit SHA) to `post-commit-lock-file`.

```yaml
jobs:
  bump:
    uses: kachick/workflows/.github/workflows/reusable-bump-flake-lock.yml@main
    with:
      app-id: ${{ vars.APP_ID }}
      fail-on-go-sum-change: true
      post-commit-lock-file: nix develop --command nix run "${WORKFLOWS_FLAKE_REF}#sync-go-version" -- . pkgs/resume pkgs/wait-job
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.APP_PRIVATE_KEY }}
```

### Multiple Go Versions

Invoke `sync-go-version` once per Go environment in `post-commit-lock-file`:

```yaml
post-commit-lock-file: >-
  nix develop .#go26 --command nix run "${WORKFLOWS_FLAKE_REF}#sync-go-version" -- cmd/old &&
  nix develop .#go27 --command nix run "${WORKFLOWS_FLAKE_REF}#sync-go-version" -- .
```

### Local Run

```console
nix run github:kachick/workflows#sync-go-version -- .
```
