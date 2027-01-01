# E14 · contract 3 smoke

[Scheduler v2 and ownership](https://github.com/SBKubric/sane-3x-ui/issues/294#issuecomment-8042272279) · [Immutable B0 and incoming PR heads](https://github.com/SBKubric/sane-3x-ui/issues/310#issuecomment-8042261898).

PRs to `feat-multiple-routes` in the panel test the proposed merge against the
reviewed monitoring and orchestrator commits in `.github/workflows/e14-smoke.yml`.
Start at B0. For a new pair, update the two full `ref` SHAs by reviewed PR;
never treat a moving branch or the historical B0 checks as candidate evidence.
Panel CI selects its scope separately. Peer PRs do not trigger this workflow.

From the panel checkout, with sibling checkouts at those exact revisions:

```sh
E14_MON=../sane-3x-ui-monitoring E14_ORCH=../sane-3x-ui-orchestrator python3 tools/e14/test_contract.py
(cd ../sane-3x-ui-monitoring && go test -mod=readonly -race -count=1 -timeout=3m ./internal/panel ./internal/panel/paneltest)
```

The first command compares source declarations (version, header, route set,
monitoring CLI flags). It is sensitive to formatting and renames; inspect
failures before changing expectations. The second runs the existing client
and HTTP stub tests. No fleet schemas, inventory, live hosts or secrets are
needed. This is not payload compatibility, an Ansible run, live M95, W07/W08,
or release evidence. E00 owns shared fixtures. Keep S05, core and product
candidates separate; revert the smoke PR to remove this integration-only check.

## CI scope for the integration queue

Group related changes into a reviewable unit. During development, run the focused
regressions first. Before integration, run the full affected module and applicable
handoff, PostgreSQL and contract checks on the final tree. Reuse an identical
verified tree and inputs; recheck when the base, dependencies or tooling change.

Every integration PR runs Fleet, schema and cross-repository checks, formatting
and the tagged descriptor handoff. Only a verified merge changing exclusively
paths allowed by `tools/e14/panel_scope.py` may omit the heavy root Go suite.
Keep shared inputs (including `fleet/contracts` and `tests/fleet/fairshare`)
out of that list. When adding a root consumer, update the selector and test it
with `python3 tools/e14/test_panel_scope.py` in the same PR.

Every tenth CI workflow run, unknown scope, other PR targets and manual CI
runs select the full panel checks. Before promotion require full panel, Fleet
and cross-repo regression on the release candidate regardless of PR scope.
Release analysis runs on version tags and manual dispatch, not PRs. Nothing
here substitutes for device or cloud acceptance.
