# AGENTS.md — Runner Orchard

Runner Orchard puts spare Macs to work as GitHub Actions self-hosted runners
for iOS and macOS projects, with runner setup and maintenance, local status
reporting, power management, a lightweight web console, and Windows and
containerised Linux workers. See README.md for architecture and
[CONTRIBUTING.md](CONTRIBUTING.md) for rules: this is a public repository —
no organization, host or infrastructure names, synthetic examples only.

# Worktrees

Keep `runner-orchard/main` on `main` with no task work. Do each task in its
own worktree: `scripts/wt add <slug> [branch]` creates
`runner-orchard/.wt/<slug>` (default branch `feat/<slug>`). After merge, run
`scripts/wt rm <slug> --delete-branch`. Do not use tool-specific worktree
directories.

# Testing

Run Python tests from `macos/` and shellcheck on changed shell scripts; see
[CONTRIBUTING.md](CONTRIBUTING.md). Never install a root service or register
a runner as part of an automated test.

# Runner labels

Workflows must select self-hosted runners only by `self-hosted` plus the
function (capability) label the job needs — no OS, architecture or machine
labels in `runs-on`. Never borrow another function's label; platform
differences are detected inside the job. Any machine given a function label
must be able to take that function's jobs. Orchard owns runner registration,
groups and labels.
