# AgentD transport and Docker qualification

## Restore the configured 2.6.0 agent image

There is no Makefile. The canonical stamped builder is `docker/build.sh`.
From the v2.6.0 Docker sources at `ade70040b8700bacd6311e098f9cf5c10890d438`:

```sh
AGENTD_VERSION=2.6.0 AGENTD_COMMIT=ade70040b8700bacd6311e098f9cf5c10890d438 ./docker/build.sh agent
docker image inspect agentruntime-agent:2.6.0 --format '{{.Id}} {{json .Config.Labels}}'
```

`agent` builds the combined Claude/Codex image; it also tags `latest`. The script
passes host UID/GID and pins provider versions in `docker/Dockerfile.agent`.
Use `all` for release preparation when all four stamped images are needed.
This operation creates an image, without replacing or restarting AgentD.

## Session GET latency

`writeV1Session` formerly replayed every event from sequence zero to reconstruct
activity on every status request. `ListEvents` copies raw provider output and uses
the same single SQLite connection as appends. Its paging loop could chase a moving
streaming tail. The returned activity could even describe events newer than the
session row returned in that response.

The server now retains derived metadata and a sequence cursor for up to 256 session
views. Derived state is copied under short mutexes; replay performs storage IO without
holding a cache lock. Concurrent readers publish only newer generation/cursor
states, so a cached snapshot remains available during another poll's replay. Repeated polls consume only new events through the requested
snapshot sequence. Generation changes and eviction reconstruct from immutable
history; failed reads invalidate their original entry state without erasing newer results. No provider output is cached. An older
in-flight snapshot cannot replace a newer cached cursor. Cold reconstruction still
costs a full replay; no database schema or durability settings changed.

Reproduce the local SQLite load profile (11 concurrent provider writers, each
starting with 1000 records containing 8 KiB raw output, parallel GET handlers):

```sh
mkdir -p .artifacts/transport-isolation/tmp
TMPDIR="$PWD/.artifacts/transport-isolation/tmp" go test ./pkg/api -run '^$' -bench BenchmarkGetSessionConcurrentStreaming -benchtime=2s -count=1 -benchmem -cpuprofile .artifacts/transport-isolation/poll.cpu -mutexprofile .artifacts/transport-isolation/poll.mutex
go tool pprof -top .artifacts/transport-isolation/poll.cpu
```

On the development Mac, the final matched 20-operation runs measured 140.65 ms
vs 12.92 ms/op and 26.13 MB vs 0.293 MB allocated per operation (about 10.9x
throughput and 89x fewer allocated bytes). Parallel benchmark ns/op measures
elapsed time divided by operations; it is not single-request or p95 latency. These are local synthetic
measurements, not serving-daemon latency or provider-run proof. CPU profiles include
history setup as well as timed polls; benchmark timing excludes setup. Profiles
show substantial SQLite/syscall work and database/sql synchronization.

## Qualification

Default gates: `go build ./...`, `go test ./...`, `go vet ./...`.
Use `go test -race ./...` where feasible. Docker checks are opt-in and use only
fixture containers, scratch data and session-specific cleanup:

```sh
TMPDIR="$PWD/.artifacts/transport-isolation/tmp" AGENTRUNTIME_DOCKER_INTEGRATION=1 AGENTRUNTIME_DOCKER_TEST_IMAGE=agentruntime-agent:2.6.0 AGENTRUNTIME_DOCKER_POLICY_IMAGE=agentruntime-agent:2.6.0 go test ./pkg/runtime -run '^(TestDockerDirectAttach_ReconnectsStdinAndRecoversOrderedOutput|TestDockerRestrictedWorkspaceQualification|TestDockerProviderPermissionsEgressAllowlistEnforcesHosts|TestDockerRestrictedCodingHostWriteIsolation)$' -count=1 -v
TMPDIR="$PWD/.artifacts/transport-isolation/tmp" AGENTRUNTIME_DOCKER_INTEGRATION=1 go test ./pkg/api -run '^TestDockerClaudeToolPolicyNoTurn$' -count=1 -v
```

The tool probe runs the resolved command with networking disabled, no credentials
or host mounts, sends only initialize/rule-readback controls and verifies provider
effective rules. It never sends a user message or opens a model turn.

Apex owns serving-binary installation and live verification. After deployment,
check build identity, poll 11 streaming fixture sessions under the real client
deadline, and verify provider approvals/denials against scratch workspaces. Never
copy over the running macOS binary: use the established atomic-install/rollback
procedure. Local tests do not prove serving-runtime or paid-provider behavior.

## Independent review: partial input delivery

A short stdin write (even one returning no error) is failed delivery. Any write
error retires and closes input; a writer queued before retirement rechecks state
after acquiring its gate. No fragment or replacement is retried, and incomplete
steer input cannot authorize a superseded turn boundary. Closing input occurs
outside the transport state lock. A returned cancellation is delivery uncertainty,
not proof that the provider consumed zero bytes.
