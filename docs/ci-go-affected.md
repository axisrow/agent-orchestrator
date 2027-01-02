# Go affected packages (SHADOW only)

From the repository root with Node 24.2+ and trusted local Git and Go binaries:

```sh
node --test scripts/ci-go-affected.test.mjs
node scripts/ci-go-affected.mjs "$(git rev-parse HEAD^1)" "$(git rev-parse HEAD)" pr
```

Supply two full commit IDs. For merge replay use the first parent and the
merge commit. The comparison is directly between those trees. Only explicit
`pr` models narrowing. Use `main`, `stable` or `full` for full coverage.
This prints one JSON diagnostic and never schedules jobs or runs project tests.

- `all` inventories backend package paths across build tags. `prediction` is
  the static estimate. Follow production imports in reverse transitively,
  then test imports once. Test edits seed their own package only. Include
  subprocess builds of cmd/ao and retain tmux, shellterm, agentlaunch and
  CLI shell consumers. This cannot prove coverage of dynamic dependencies.
- `predictionReason` explains the estimate. Deletions, renames, changes
  outside regular backend Go sources (including workflows and shared inputs),
  unknown paths, over 100 changes or over 100 affected packages predict all.
- `affected` and `reason` include the safety fallback. An offline
  `go list -mod=readonly -buildvcs=false -json ./...` checks the committed
  backend in a temporary directory with workspace module metadata. No
  toolchain or module downloads. `parity` reports active local imports,
  missing edges and inventory differences. Extra static edges from other
  platforms are conservative. Missing cache/toolchain, incomplete evidence,
  unsupported headers or mismatches mean full coverage. Null inventory with
  `full: true` means unknown, never an empty test set.

Adapted from [OrchestratorInc/agent-orchestrator #10712](https://github.com/OrchestratorInc/agent-orchestrator/blob/5044cd68bf7f5890ac5ba0224766acff257b93f0/scripts/ci-go-affected.mjs)
under [Apache-2.0](../LICENSE). The fork emits diagnostics only. Existing
native gates, full commands and race shards remain authoritative.
