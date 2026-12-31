# bump-flake-lock

Update `flake.lock` and create a pull request with GitHub App.

Optionally runs a command after `flake.lock` is updated (for example, to update related CI dependencies) and commits the generated changes before opening the pull request.

## Flow

```mermaid
flowchart TD
  subgraph Plan["Plan phase (read-only checkout, no App token)"]
    Start["Scheduled / manual run (github.token read-only checkout, persist-credentials: false)"]
    Switch["git switch -C <branch> and nix flake update --commit-lock-file"]
    PostCmd{"post-commit-lock-file set?"}
    RunPost["Run post-command (with WORKFLOWS_FLAKE_REF, no GitHub tokens)"]
    CommitPost["If working tree changed: leakcheck (title + staged diff) and git commit"]
    CheckCommits{"Commits ahead of default branch?"}
    NoOp["Write has_actions=false and exit 0 (no App token minted)"]
    PayloadCheck["Build PR body (flake.lock diff + provenance) and leakcheck (title, body, log, diff)"]
    PlanFile["Write bump-flake-lock-plan.json (headCommit, has_workflow_changes) + has_actions=true"]
  end

  subgraph Apply["Apply phase (if has_actions == true, short-lived App token)"]
    Mint["Mint GitHub App token (workflows: write only if has_workflow_changes)"]
    VerifyHead["Verify HEAD matches planned headCommit"]
    ResolveBranch{"Matching open PR exists?"}
    ReuseBranch["Reuse open PR branch name"]
    NewBranch["Append random 6-hex suffix"]
    Push["gh auth setup-git and git push headCommit --force"]
    CreatePR["gh pr create"]
    EditPR["gh pr edit --body"]
    GoSumGate{"fail-on-go-sum-change and go.sum changed?"}
    FailGoSum["Exit non-zero (PR stays open for review)"]
  end

  Start --> Switch --> PostCmd
  PostCmd -->|"yes"| RunPost --> CommitPost --> CheckCommits
  PostCmd -->|"no"| CheckCommits
  CheckCommits -->|"no"| NoOp
  CheckCommits -->|"yes"| PayloadCheck --> PlanFile
  PlanFile --> Mint --> VerifyHead --> ResolveBranch
  ResolveBranch -->|"yes"| ReuseBranch --> Push --> EditPR --> GoSumGate
  ResolveBranch -->|"no"| NewBranch --> Push --> CreatePR --> GoSumGate
  GoSumGate -->|"yes"| FailGoSum
```

## Usage

### Reusable Workflow

```yaml
name: Bump Dependencies

permissions:
  contents: read

on:
  schedule:
    # Run once a month on the 1st with distributed hour and minute
    - cron: '17 3 1 * *'
  workflow_dispatch:

jobs:
  bump:
    uses: kachick/workflows/.github/workflows/reusable-bump-flake-lock.yml@main
    with:
      app-id: ${{ vars.APP_ID }}
      environment: bot # Optional: restrict APP_PRIVATE_KEY to a main-only GitHub Environment
      # Optional: run custom package to update related files (WORKFLOWS_FLAKE_REF matches this workflow SHA)
      fail-on-go-sum-change: true
      post-commit-lock-file: nix develop --command nix run "${WORKFLOWS_FLAKE_REF}#sync-go-version" -- .
      post-commit-lock-file-title: 'Sync Go version with flake.lock'
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.APP_PRIVATE_KEY }}
```

### Tips: Distribute Schedules Across Repositories

See [Distribute Schedules Across Repositories](../../docs/onboarding.md#distribute-schedules-across-repositories) in the onboarding guide for recommended schedule rules and helper scripts.

### CLI

```console
nix run github:kachick/workflows#bump-flake-lock -- --help
```
