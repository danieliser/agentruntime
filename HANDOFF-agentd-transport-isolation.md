# HANDOFF — agentd-transport-isolation

Owner: Daniel. Integration/deployment/live verification: Apex.
Worktree: `/Users/danieliser/Toolkit/agentruntime-wt/transport-isolation`
Branch: `fix/transport-isolation-20261103`; base `ade70040b8700bacd6311e098f9cf5c10890d438` (2.6.0).

## Items

1. **Done: restore the missing image.** Confirmed `No such image` before building.
   There is no Makefile; the canonical stamped builder is `docker/build.sh`.
   Executed from this worktree, with unchanged v2.6.0 Docker sources:
   ```sh
   AGENTD_VERSION=2.6.0 AGENTD_COMMIT=ade70040b8700bacd6311e098f9cf5c10890d438 ./docker/build.sh agent
   docker image inspect agentruntime-agent:2.6.0 --format '{{.Id}} {{json .Config.Labels}}'
   ```
   Inspection: `sha256:9f3e107f49c79ebf8d9429a461c7e7da3f7027805f76e9d03cded2c9d00b81c5`,
   version `2.6.0`, revision `ade70040b8700bacd6311e098f9cf5c10890d438`, provider `all`.
   The canonical builder also tags `latest`. No running container or daemon was replaced.

2. **Done: session GET slow path and native write cancellation.** The old
   `writeV1Session` replayed all events, including raw output, for every status
   poll through SQLite's single connection. Paging could chase newer output than
   the returned session row. A failing snapshot regression demonstrated that.
   Cache derived activity/cursors per session, bound replay to the snapshot tail,
   reconstruct after generation changes/restart/eviction, invalidate failed reads,
   and let queued readers cancel. Cache-wide locking never covers storage IO.
   The native transport also ignored cancellation while queued behind a writer
   or blocked inside stdin Write; deterministic pipe tests failed before the fix.
   Cancellation now closes uncertain input and retires the transport, without
   authorizing a cancelled steer boundary or retrying possibly partial input.
   Added a real GET-handler benchmark with 11 concurrent streaming SQLite writers,
   1000 historical 8 KiB raw records per session, and active native-session metadata.
   Matched 20-op baseline/final runs: **140.65 → 12.92 ms/op** and
   **26.13 → 0.293 MB/op** (about 10.9x throughput, 89x fewer allocated bytes).
   This is synthetic parallel throughput, not serving latency or a p95 measurement.

3. **Done within qualified provider capabilities: transport and tool enforcement.**
   Existing commit `37aa4dc` introduced durable provider approvals; `902faad`
   added exact empty Codex MCP consent. Verified existing session/request-ID scope,
   one response, durable idempotency, denial and refusal to resurrect consent.
   Added `provider_permissions.allowed_tools` and `denied_tools` for restricted
   Docker Claude: exact inventory, empty allowlist disables all built-ins,
   deny wins, no preapproval/bypass flags, strict empty MCP and safe-mode launch.
   Lists survive manifest hashing and resume. Capabilities and typed client expose
   `tool_policy_agents: ["claude"]`. Invalid expressions, duplicate/empty names,
   conflicting MCP/preapproval configuration and unsupported profiles fail closed.
   **Skipped/unsupported:** arbitrary Codex inventory lists have no qualified
   adapter API; they return `execution_policy_unsupported` rather than being ignored.
   Codex's existing approval allow/decline transport remains tested.
   A no-turn Docker probe confirms Claude's effective rules for overlap/deny-only/
   empty inventory, without credentials, mounts, network or model calls. A separate
   restricted coding Docker probe proves allowed workspace writes, inaccessible
   outside-host/symlink sentinel and Docker socket, and unchanged outside data.

## Commits and files

- `abe9d15` — `perf(api): bound and incrementally project session activity`
  (`pkg/eventstream/activity.go`, snapshot/cache tests, server/session view,
  `pkg/api/session_poll_benchmark_test.go`).
- `6ecbd54` — `fix(transport): cancel queued and blocked native input writes`
  (`pkg/nativeprotocol/claude_steer.go`, transport constructor and pipe regressions).
- `d6b5dd5` — `feat(permissions): enforce exact restricted Docker Claude tool lists`
  (API schema/admission/resolver/capabilities, agent flags, typed client,
  unit/no-turn Docker tests and host-isolation integration fixture).
- `ad05c74` — `test(api): join async fixtures and check timeout proof order`
  (`pkg/api/runtime_resolver_test.go`, `restricted_local_async_test.go`,
  `v1_session_test.go`). Documentation is the final `docs(agentd): record transport isolation qualification` commit (this handoff).
- Documentation: `docs/execution-policy.md`, `docs/transport-isolation.md`,
  `CHANGELOG.md` `[Unreleased]`, this handoff.

## Validation

Final qualified default suite: **`go test ./...` PASS**, receipt
`test-final-alone.log` and `final-alone-status.txt` (no omitted tests).
Focused race suite: **PASS** across eventstream/nativeprotocol/API/agent/client,
receipt `race-focused-final2.log`. It selects activity/cache/snapshot cancellation,
blocked/queued/native steer cancellation, exact inventory/manifest/resume,
provider permissions/approvals, maintained warm prompts and timeout receipts.
Post-commit **`go build ./...` PASS** and **`go vet ./...` PASS**,
receipt `build-vet-qualified-status.txt`, `build-qualified.log`, `vet-qualified.log`. Raw local evidence is in
`.artifacts/transport-isolation/` (ignored; not release input).

Completed Docker proofs:
- Direct native attach, detach/reattach stdin and ordered retained stdout/stderr: pass.
- Restricted workspace / read-only research policy / direct egress refusal: pass.
- Restricted coding host allowlist, denied host attribution and scoped cleanup: pass.
- Restricted coding host-write/symlink/socket isolation: pass.
- Claude effective tool rules without a model turn: all three cases pass.

Red/green evidence: `activity-red.log`, `cache-cancel-red.log`, `write-red.log`,
`steer-cancel-red.log`, `tools-red.log`, `final-focused.log`,
`race-focused-final2.log`, `docker-proof.log`, `docker-tools-isolation.log`.
Profiles: `poll-before.cpu`, `poll-before.mutex`, `poll-after.cpu`,
`poll-after.mutex`; these earlier profiles include fixture history setup.
Final matched benchmark receipts: `benchmark-baseline-final.log` and
`benchmark-after-final.log`. Final fixtures were rooted under this worktree via TMPDIR; the initial baseline used disposable Go OS-temp fixtures.

Failures preserved, not treated as success: a broad race run hit a 5-second
parser performance assertion under instrumentation/load and an overstrict timeout
ledger-adjacency assertion; no data-race report appeared. Default suite attempts
also exposed a 1-second synthetic worker-start deadline, premature async fixture
teardown and a short warm-lease timing race. Timeout proof now requires exactly one
ordered intent/dispatch/terminal proof and terminal last, preserving interleaved
retained provider records. Fixture setup still enforces the 500ms HTTP deadline;
only worker-start setup gets 5s. Resolver teardown joins the terminal receipt before
removing fixture directories. The final default full suite passed. The additional `-race -count=3` fixture
stress run still failed one pending-qualification setup (version/probe result
unqualified and no sandbox marker); no other case in that repeat run failed.
The startup allowance is not a claim that this separate qualification flake is
fixed. The earlier 20ms lease-expiry stress failure also remains documented.
Neither failure is hidden by the passing focused transport/tool suite.

Staged-diff gitleaks scans passed for all four code/test commits. A broader directory scan
also flagged unchanged baseline `README.md:508`; its value was never printed or
copied. No new finding was suppressed or added to an allowlist.

## Migrations and live boundaries

No migrations, dependency additions, schema changes, live DB/config writes,
model turns, pushes, merges, releases, live binary replacement or daemon
restart. `~/.local/bin/agentd` and the daemon at `127.0.0.1:38093` were untouched.
The only configured shared-state repair was the explicitly authorized image build.
Public HTTPS probes qualified egress; no messages were sent to people and no live credentials were printed or copied.

## Apex verification and rollback

1. Integrate/review commits and run the default gates plus the Docker commands in
   `docs/transport-isolation.md`; its exact rebuild and benchmark commands are ready.
2. Deploy only through the established stamped-image/atomic-binary installation
   procedure in `agentd-deploy-mechanics.md`. Preserve the previous binary and image
   references. Never copy over the running macOS executable. Apex owns restarts.
3. With the existing authenticated client, verify serving build identity and
   `provider_permissions.tool_policy_agents`; poll at least 11 concurrent scratch
   streams under the actual persistctl client deadline. Measure per-request tail
   latency, not just throughput. Verify pending approvals, exact allow/deny scope,
   cancellation/unknown delivery and retained event/receipt consistency.
4. Use scratch workspaces for any supervised provider canary. The local no-turn
   probes do not prove paid-provider behavior or serving-runtime deployment.
5. Roll back by atomically restoring the previous binary through the established
   deployment procedure. No data rollback is needed. For source rollback, revert
   the new commits in reverse order. Keep the restored 2.6.0 image while it is the
   configured runtime image; do not prune images or containers used by live sessions.

Risks/limits: cold or evicted activity still replays history; cache metadata is
volatile and capped at 256 session entries. Exact arbitrary Codex inventories are
unsupported. Tool controls are not an OS boundary: allowed Bash can perform file
operations. Docker host mount isolation is the host-write boundary. Live client
latency, live daemon identity, paid turns and post-deploy approval behavior remain
Apex verification, not claims made by these local tests.
