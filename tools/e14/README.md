# E14 · contract 3 smoke

[Scheduler v2 and ownership](https://github.com/SBKubric/sane-3x-ui/issues/294#issuecomment-8042272279) · [Immutable B0 and incoming PR heads](https://github.com/SBKubric/sane-3x-ui/issues/310#issuecomment-8042261898).

Stack and promotion PRs in the panel test the proposed merge against the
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
candidates separate; do not promote when peer evidence is stale.

## CI scope for the integration queue

Follow the [stack and promotion policy](../../docs/agents/testing.md#which-tests-to-run).
For #278 keep `feat-multiple-routes` as the stack. For new parent issues use
`stack/issue-nnn`. The full suite runs on the aggregate PR into `main`.
Before promotion update both peer pins to the reviewed candidate revisions;
compare the result with the actual coordinated trees. A passing pinned smoke
alone does not validate later changes to either peer.
