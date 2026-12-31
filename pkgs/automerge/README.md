# automerge

Merge eligible bot pull requests via polling.

## Flow

```mermaid
flowchart TD
  subgraph Plan["Plan phase (read-only github.token + optional GEMINI_API_KEY)"]
    Start["Scheduled run on default branch"]
    List["gh pr list (open PRs with headRefOid)"]
    Det{"Deterministic checks (bot, not draft, no veto/block label, MERGEABLE, green CI, version policy, maintainer approval for Copilot)"}
    Skip1["Record Skip (no label, retry on next poll)"]
    Diff["gh pr diff"]
    OSV{"OSV-Scanner diff (base branch osv-scanner.toml)"}
    SkipErr["Fail-closed: Record Skip for next poll"]
    LLM{"Optional LLM veto (Gemini API via x-goog-api-key, concurrent)"}
    PlanFile["Write automerge-plan.json + has_actions / has_merges outputs"]
    SummaryNoAction["Write step summary (no writes needed)"]
  end

  subgraph Apply["Apply phase (if has_actions == true, short-lived App token, no GEMINI_API_KEY)"]
    Mint["Mint GitHub App token (contents/workflows: write only if has_merges)"]
    Verify["Re-fetch PR and verify OPEN state, headRefOid, baseRefName"]
    Block["Add automerge:blocked + request reviewer + REQUEST_CHANGES"]
    Veto["Add automerge:vetoed + request reviewer + REQUEST_CHANGES"]
    Merge["gh pr merge (--delete-branch --match-head-commit headRefOid)"]
    MergeSkip["head moved or conflict: Record Skip"]
    Comment["leakcheck + post merge comment"]
    SummaryApplied["Write combined step summary"]
  end

  Start --> List --> Det
  Det -->|"temporary / ineligible / already labeled"| Skip1 --> PlanFile
  Det -->|"policy block (e.g. major bump)"| PlanFile
  Det -->|"eligible"| Diff
  Diff -->|"fetch error"| SkipErr --> PlanFile
  Diff -->|"ok"| OSV
  OSV -->|"new CVE found"| PlanFile
  OSV -->|"scan error"| SkipErr
  OSV -->|"clean or no supported lockfiles"| LLM
  LLM -->|"disabled or no risks"| PlanFile
  LLM -->|"risk detected"| PlanFile
  LLM -->|"missing key / timeout / error"| SkipErr

  PlanFile -->|"has_actions == false"| SummaryNoAction
  PlanFile -->|"has_actions == true"| Mint --> Verify
  Verify -->|"block"| Block --> SummaryApplied
  Verify -->|"veto"| Veto --> SummaryApplied
  Verify -->|"merge"| Merge
  Merge -->|"conflict / head mismatch"| MergeSkip --> SummaryApplied
  Merge -->|"merged"| Comment --> SummaryApplied
```

## Background & Motivation

Maintaining safe bot merges across `kachick/*` repositories requires strict security boundaries and shared rules.

1. **Safe token isolation via polling**:
   Merging with `github.token` blocks downstream workflows (such as CI or release jobs) due to GitHub event recursion limits. Passing GitHub App secrets into `pull_request` or using `pull_request_target` exposes credentials to untrusted code. Running scheduled polling workflows from the default branch keeps private keys out of pull request contexts while minting short-lived App tokens that trigger downstream jobs cleanly.
2. **Centralized merge policy**:
   Keeping bot allowlists, version bump rules, differential vulnerability scans, and LLM veto logic in one repository ensures consistent safety standards without per-repository setup toil.

## Security Requirements & Invariants

Preserve the following invariants when modifying or extending `automerge`:

1. **Negative Veto Only (Never Positive Allow)**:
   - Vulnerability scans and LLM veto act strictly as **negative veto filters** _after_ all deterministic checks pass (allowed bot author, non-draft status, `MERGEABLE` state, completed green CI checks, and allowed version bump).
   - Never invert this flow to a positive "allow" model (such as merging because an LLM approved a diff, or letting an LLM bypass failing CI or major version blocks). In a positive allow model, prompt injection or model hallucinations directly cause unauthorized merges.
   - Keep the LLM strictly as a stateless risk analyzer: do not tell the model its pipeline role (such as "you are the final check" or "CI already passed"), and do not ask it whether to merge. How the model reacts to role pressure or prior green checks is unpredictable; Go code controls the workflow and makes the final veto decision from the reported severity.

2. **Negative State Only (`automerge:vetoed`, `automerge:blocked`)**:
   - Pull request labels are used strictly as negative filters to stop automatic merging.
   - Because labels only deny merges, label tampering cannot escalate privileges:
     - Removing a label simply causes deterministic checks, vulnerability scans, and LLM veto to run again from scratch.
     - Adding a label only postpones merging.
   - Never introduce positive labels (such as `automerge:approved`) to authorize merges, because labels can be modified by bots or collaborators.

3. **Fail-Closed on Uncertainty or Error**:
   - Any unrecognized PR title, unknown Renovate table row, diff fetch failure, scanner error, missing API key, or LLM timeout must skip or block the merge. Never fall back to merging unverified changes.

4. **Trusted Baseline & Credential Isolation**:
   - Differential vulnerability scans (`osv-scanner`) must always use configuration (`osv-scanner.toml`) from the trusted base branch, never from the patched PR tree.
   - Pass API keys via environment variables and HTTP headers (`x-goog-api-key`), never via CLI flags or URL query parameters where process tables (`ps`) or network error logs could expose them.
   - Split evaluation (`--mode=plan`) and writes (`--mode=apply`) so the GitHub App token is minted only when at least one write action is needed and never lives during Nix builds, diff fetching, scanning, or LLM calls. Request `contents: write` and `workflows: write` only when `has_merges` is true. The apply step runs the pre-built binary directly, never receives `GEMINI_API_KEY`, re-checks PR `OPEN` state, head SHA, and base branch before each write, and merges with `--match-head-commit <headRefOid>` so changes between plan and apply fail closed.

## Implementation Limits & Operational Choices

- **PR review approvals and Copilot code review**:
  - GitHub blocks an account or App from approving its own pull requests. Managing a second bot account just to click approve adds secret management toil without real security value.
  - With [Copilot code review auto-approval](https://github.blog/changelog/2026-09-01-copilot-code-review-can-now-approve-pull-requests/) enabled, Copilot reviews diffs and can submit approvals that count toward required approvals in repository rulesets.
  - Copilot reviews default to comments only. Submitting real approvals (`APPROVED` state) requires turning on "Allow Copilot to approve pull requests" in repository or organization settings.
  - Copilot approvals act as positive approvals, while `automerge` LLM veto and OSV-Scanner act as negative veto filters. Keeping both provides defense in depth:
    - In a real test ([`kachick/infra-test#1`](https://github.com/kachick/infra-test/pull/1#pullrequestreview-5548352008)), a pull request titled "Add Copyleft license" added an MIT license instead. Copilot noted the difference in its summary table but still recommended approval without flagging a problem.
    - Relying only on positive approvals allows subtle mismatches or prompt injections to pass through. Keeping negative veto filters (`automerge:vetoed`) remains essential.
  - **Billing protection and bot PR limits in personal repositories**:
    - GitHub charges AI credit consumption to the pull request author, not the repository owner. This protects public repositories from billing drains by spam pull requests from forks.
    - Because third-party bots (such as Renovate or Dependabot) do not hold personal Copilot licenses, automatic reviews do not run for bot pull requests in personal repositories.
    - Therefore, personal repositories cannot rely on Copilot code review for automated bot merges. Running custom LLM veto (`llm-veto`) with controlled API keys remains necessary to inspect bot pull requests.
  - **Trap: Do not require approvals (`required_approving_review_count >= 1`) in personal repositories**:
    - Because bot pull requests never receive Copilot reviews, requiring approvals will permanently block unattended merges for Dependabot and Renovate.
    - Keep `required_approving_review_count = 0` in personal repository rulesets to preserve unattended bot automerge.
  - **Review approval requirement for Copilot agent PRs (`copilot-swe-agent`)**:
    - Unlike version bump bots (Dependabot, Renovate), Copilot coding agent PRs contain arbitrary code changes.
    - To prevent untrusted changes or prompt injections from auto-merging, `automerge` requires an explicit `APPROVED` review from a maintainer (the configured reviewer or repository `OWNER`/`COLLABORATOR`/`MEMBER`) before merging Copilot agent PRs.
    - When approval is missing or changes are requested, `automerge` skips the PR without noisy labels until a maintainer approves it.
- **Why `gemini-helium` with Flex inference, `thinkingLevel: "medium"`, and cache writes off**:
  - Starting 2027-01, Flash introductory pricing ends and doubles to match `gemini-helium`. Using `gemini-helium` with `serviceTier: "flex"` (50% discount) adopts the newer model early without date-based switching branches.
  - Because polling runs on spread-out schedules across repositories (e.g. every 6 hours), requests rarely hit the 5-minute implicit cache TTL. Setting `cacheControl.mode: "OFF"` avoids the 1.25x cache write surcharge starting in 2027-01.
  - `gemini-helium` defaults to `thinkingLevel: "high"`. Explicitly setting `thinkingLevel: "medium"` limits billed thinking tokens while keeping review quality for PR veto.
  - Both `gemini-thinking-level` and `gemini-service-tier` can be overridden per caller in `reusable-automerge.yml` (or via CLI flags / env vars). Passing an empty string (`''`) omits the field from the request JSON (for models that do not support it, or to use Standard tier).
  - Flex inference requests can wait 1-15 minutes, so the HTTP client uses a 20-minute timeout and retries only `429` / `503` responses (up to 3 times with exponential backoff). Client timeouts, `400` config errors, and network errors fail closed without retrying.
  - During the plan phase, LLM veto calls run concurrently (up to 5 at a time) after OSV-Scanner checks finish, so Flex waits overlap across multiple pull requests before apply runs.
  - **Private repository caution**: Flex is cost-effective on public repositories with free GitHub-hosted runners. On private repositories with billed runners, waiting 1-15 minutes per PR can cost more in runner minutes than the API discount saves; reconsider `serviceTier: "flex"` and `timeout-minutes: 360` before using LLM veto on private repositories.
- **Why OSV-Scanner runs before LLM veto**:
  - `osv-scanner` deterministically compares base and PR trees to catch newly introduced CVEs in supported lockfiles (`go.mod`, `Cargo.lock`, `package-lock.json`, etc.). Note that `flake.lock` is not directly supported by `osv-scanner` and is inspected by `nix-diff-closures` instead.
  - Running this check first rejects known vulnerabilities immediately without spending LLM API tokens.
- **Why negative labels are attached on block or veto**:
  - Tagging `automerge:vetoed` prevents subsequent polling runs from calling the LLM API repeatedly on the same rejected diff. Removing the label re-enables evaluation on the next run after updating the review bot or pushing new commits.
  - Tagging `automerge:blocked` on policy blocks (such as major updates) allows cross-repository filtering. Transient states like pending CI or merge conflicts are not labeled because they resolve on their own.
  - Quick filter links across repositories:
    - [Vetoed pull requests (`label:automerge:vetoed`)](https://github.com/pulls?q=is%3Apr+is%3Aopen+user%3Akachick+label%3Aautomerge%3Avetoed)
    - [Blocked pull requests (`label:automerge:blocked`)](https://github.com/pulls?q=is%3Apr+is%3Aopen+user%3Akachick+label%3Aautomerge%3Ablocked)
    - [All pull requests requiring review](https://github.com/pulls?q=is%3Apr+is%3Aopen+user%3Akachick+label%3Aautomerge%3Avetoed%2Cautomerge%3Ablocked)
- **Why LLM inputs are bounded**:
  - Pull request descriptions and diffs are reordered and truncated before calling the LLM API to control token usage and keep model focus on high-signal changes.
- **Why not [`google-gemini/gemini-api-cli`](https://github.com/google-gemini/gemini-api-cli) for LLM veto**:
  - `gemini-api-cli` is a shell CLI built for coding agents and scripts to use media generation, file uploads, and managed agents via the Gemini Interactions API.
  - `automerge` is already a Go binary that makes a single `generateContent` HTTP call with a JSON schema using only the Go standard library (`net/http`, `encoding/json/v2`) and `x-goog-api-key` header auth.
  - Calling another Go binary as a subprocess adds JSON envelope parsing, weakens `httptest`-based unit tests, and pulls in ~30 third-party Go dependencies (such as TUI and OS keychain libraries) plus Nix `vendorHash` maintenance toil.
  - As of 2026-11, `gemini-api-cli` is still in beta (v0.5) with possible breaking changes, and structured JSON output still requires building a request JSON body manually (`--body`).
- **Side benefits of polling**:
  - Because the job only inspects pull requests whose checks have already completed, it finishes quickly without holding runners open (no need for [`kachick/wait-other-jobs`](https://github.com/kachick/wait-other-jobs)) and requires no per-repository branch protection check lists.

## Usage

### Reusable Workflow

```yaml
name: Automerge bot PRs

permissions:
  contents: read
  pull-requests: read
  checks: read
  statuses: read

on:
  schedule:
    # Pick a distinct minute per repository to spread out API requests
    # e.g. run `gh api repos/:owner/:repo --jq '.id % 60'`
    - cron: '17 */6 * * *'
  workflow_dispatch:

jobs:
  automerge:
    uses: kachick/workflows/.github/workflows/reusable-automerge.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
      environment: bot # Optional: restrict secrets to a main-only GitHub Environment
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.SAMU_APP_PRIVATE_KEY }}
```

### With LLM Veto (Optional)

```yaml
jobs:
  automerge:
    uses: kachick/workflows/.github/workflows/reusable-automerge.yml@main
    with:
      app-id: ${{ vars.SAMU_APP_ID }}
      environment: bot # Optional: restrict secrets to a main-only GitHub Environment
      llm-veto: true
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.SAMU_APP_PRIVATE_KEY }}
      GEMINI_API_KEY: ${{ secrets.GEMINI_API_KEY }}
```

### Tips: Distribute Schedules Across Repositories

See [Distribute Schedules Across Repositories](../../docs/onboarding.md#distribute-schedules-across-repositories) in the onboarding guide for recommended schedule rules and helper scripts.

### CLI

```console
nix run github:kachick/workflows#automerge -- --help
```
