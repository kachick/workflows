# betterleaks

Scan secrets across git repository history and commit messages using the Nix-built betterleaks v2 package.

## Flow

```mermaid
flowchart TD
  Start["reusable-betterleaks.yml (ubuntu-26.04, contents: read)"]
  Checkout["actions/checkout (fetch-depth: 0, persist-credentials: false)"]
  Nix["NixOS/nix-installer-action (kachick.cachix.org)"]
  Build["nix build FLAKE_REF#betterleaks"]
  Version["betterleaks version"]
  Scan["betterleaks git . --include=commit-messages,tag-messages,notes --validate=false --analyze=false --redact"]

  Start --> Checkout --> Nix --> Build --> Version --> Scan
```

## Usage

```yaml
jobs:
  betterleaks:
    uses: kachick/workflows/.github/workflows/reusable-betterleaks.yml@main
    with:
      config-path: '.betterleaks.toml' # optional
      ignore-file: '.betterleaksignore' # optional
```

## Design Decisions & Trade-offs

### Why a standalone reusable workflow instead of repository task runners

- **Avoid unnecessary full clone overhead**:
  - Scanning git commit history (`betterleaks git .`) requires the complete commit history (`fetch-depth: 0`).
  - If betterleaks ran inside caller repository task runners (like `Taskfile.yml` alongside general lint or test tasks), it would force `fetch-depth: 0` on all standard CI jobs.
  - On the other hand, using default shallow clones (`fetch-depth: 1`) by accident would silently miss historical secret leaks.
  - Isolating betterleaks into a dedicated reusable workflow scopes `fetch-depth: 0` strictly to the secret scan job, keeping general CI jobs fast and shallow.
  - Early detection (fail-fast) is no longer a primary driver: workflow runs take only 1-2 minutes anyway. Separating checkout depth and preventing missed scans are the real reasons.

### Why a Nix-built package with daily updates

- **Build from source instead of upstream release binaries**:
  - Building `betterleaks` with Nix from tagged source archives avoids trusting pre-built GitHub release tarballs directly, matching the supply chain policy in [NOTES.md](../../NOTES.md).
  - `cachixpin` pushes and pins `packages.<system>.betterleaks` on `kachick.cachix.org` so caller jobs fetch pre-built store paths without rebuilding from source on every run.
- **Catch new leak patterns faster than monthly caller bumps**:
  - Caller repository flakes typically update only once a month (for example, via `bump-flake-lock`), while secret detection rules update more frequently upstream.
  - Until [NixOS/nixpkgs#603118](https://github.com/NixOS/nixpkgs/pull/603118) is merged, `pkgs/betterleaks/package.nix` packages betterleaks v2 locally and `.github/workflows/update-betterleaks.yml` checks for new releases daily via `nix-update` (with a 3-day minimum release age).
  - Once the upstream nixpkgs PR is merged, this local package and its update workflow can be dropped in favor of `pkgs.betterleaks`.
