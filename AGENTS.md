# Agent Guidelines

## Principles

- Keep items solid and concise (around one line per item) to avoid noise for human maintainers.
- Rules here are preferred guidelines; requirements in `README.md` and `NOTES.md` always take priority.
- If instructions here conflict with requirements in `README.md` or `NOTES.md`, ask the human maintainer before taking action.
- Write only things that humans rarely get wrong but LLMs often miss, adapting to maintainer preferences.
- Design security boundaries and allowlists to fail-closed: reject or skip on unexpected inputs, errors, or uncertainty.

## Documentation Boundaries

- `README.md`: Essential daily operations and quick references (such as PR triage) for personal use; keep it solid.
- `docs/onboarding.md`: Caller onboarding, available workflows, and schedule distribution rules.
- `docs/architecture.md`: Repository-wide structure, trust boundaries, and Go package dependency diagrams.
- `pkgs/<name>/README.md`: Workflow-specific details, instructions, and package-level Mermaid flow diagrams that are not constantly needed in the root `README.md`.
- `NOTES.md`: Repository-wide topics; separate desired requirements and priorities in upper sections from current choices driven by technical constraints in lower sections.
- `AGENTS.md`: Maintainer preferences and common LLM pitfalls; keep every item concise.
- When changing workflow steps, trust boundaries, or package dependencies, update the matching Mermaid diagrams in `docs/architecture.md` and `pkgs/<name>/README.md` in the same change.
- When adding a recommended caller input, changing caller requirements, or introducing a new reusable workflow, add or update the matching rule in `pkgs/doctor` in the same change.

## Ecosystem & Language Priorities

- Keep workflows and tools general across ecosystems, but ensure compatibility and prioritize test cases in this priority order: `nix` > `go` > `rust` > `gha` > `typescript` > `shellscript` > `ruby` > `python`.
- When integrating dependency checks or tools like `osv-scanner`, keep ecosystem limits in mind (e.g., `flake.lock` is not supported directly by `osv-scanner`) and consider lockfiles in the priority order above instead of testing every pattern.
