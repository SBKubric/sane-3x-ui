# 3AX-UI proxy fork

Project guide for AI assistants: `.ai/PROJECT.md` (structure, versioning, conventions). Read it first.

## PR workflow

1. Use one `stack/issue-nnn` per parent issue in each affected repository (`nnn`
   is the positive decimal parent number). Reuse it or ask the coordinator to
   create it from current `main`. For Wayfinder #278 **reuse `feat-multiple-routes`**
   in all three repositories; do not create a second stack.
2. Branch from the stack. Open each working PR with `--base <stack>`. Run
   focused tests and check the merge candidate before integrating into the stack.
   No nested stacks, direct work PRs to `main`, or direct pushes to `main`.
3. With authorization, open one aggregate PR per repository from that stack to
   `main`. Full CI runs on opening and updates, not every tenth stack run or again
   on the merge push. Require successful full checks for the current merge tree
   before merging. See `docs/agents/testing.md`. CI does not authorize promotion,
   tag publication, live infrastructure changes or deployment.

## Agent skills

### Issue tracker

Issues live in GitHub Issues of `SBKubric/sane-3x-ui`, driven via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Default vocabulary: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `CONTEXT.md` and `docs/adr/` at the repo root (created lazily by `/domain-modeling`). See `docs/agents/domain.md`.

### Testing

Legacy code stays untested; a fix in it ships with a unit test reproducing the bug; new functionality ships with unit tests and Playwright e2e tests against the repo's Docker image. See `docs/agents/testing.md` before writing or reviewing tests.
