# AgentRuntime / AgentD

AgentD runs Claude Code and Codex as provider-native JSON sessions. It owns process execution, durable session identity, ordered event storage, replay, lifecycle controls, terminal receipts, and Docker reconstruction.

Workflow orchestration, retries, approvals, and final artifact admission belong to the caller (for example Trading Floor/DBOS).

## Current runtime model

- Claude uses bidirectional `stream-json` over stdin/stdout.
- Codex uses app-server JSON-RPC over stdio.
- Provider records are stored byte-for-byte before live publication.
- Public cursors are monotonic event sequence numbers, never byte offsets.
- Docker sessions use direct `docker attach`, retained `docker logs`, `docker wait`, and `docker inspect`—there is no execution sidecar.
- Local sessions use direct process stdio, but restart reconstruction is qualified only for Docker.

The default registry supports Claude and Codex. Old Grok/Cursor and sidecar execution methods have been retired.

## Install and run

Requirements:

- Go 1.24+
- Claude Code and/or Codex for local execution
- Docker for reconstructable isolated execution

Build and start:

```sh
go build -o agentd ./cmd/agentd
./agentd --port 8090 --runtime local
```

Or install a user service:

```sh
./install.sh
```

Useful daemon flags:

```text
--host 127.0.0.1
--port 8090
--runtime local|docker
--data-dir ~/.agentd
--plugin-config ~/.agentd/plugins.json
--docker-host ssh://user@host
--max-sessions 0
--credential-sync
--version
--build-info
--require-build VERSION@COMMIT
```

`AGENTRUNTIME_DATA_DIR` overrides the complete data root. `--data-dir` takes precedence when explicitly supplied. `AGENTRUNTIME_PLUGIN_CONFIG` overrides the external observer allowlist path when `--plugin-config` is omitted.

## Durable v1 session API

Check compatibility before submitting work:

```sh
agentd_curl() {
  curl --config <(sed 's/^/header = "Authorization: Bearer /; s/$/"/' ~/.agentd/auth.token) "$@"
}
agentd_curl -sS http://127.0.0.1:8090/api/v1/capabilities
```

AgentD binds literal `127.0.0.1` by default. Its private bearer token is created
as `~/.agentd/auth.token` with mode `0600`; private data directories use `0700`.
The helper above reads the token through a private file descriptor rather than
putting it in a URL or process argument.

The handshake reports exact build version and commit, API/event/plugin/policy
versions, listener and authentication contracts, native providers, configured
runtimes, replay persistence, Docker reconstruction, structured-output modes,
workspace profiles, maintained-container/portable-resume support, and observer
health.

## `agentctl` supervision CLI

Build the stateless CLI with `go build -o agentctl ./cmd/agentctl`. It uses the
existing v1 API and reads its bearer token from a file, never an argument or URL.
The default target is `http://127.0.0.1:38093`; `--url` or `AGENTD_URL` overrides it.
`AGENTD_TOKEN_FILE` defaults to `~/.agentd/auth.token`.

```sh
# Keep the Docker provider transport alive between turns.
./agentctl run --provider claude --model claude-haiku-5-5 --cwd "$PWD" \
  --runtime docker --keep-warm 10m --context clean \
  'Inspect the current change and summarize it'
```

`run` prints the session ID immediately. Options are `--provider claude|codex`,
`--model M`, `--effort E`, `--cwd DIR`, `--runtime local|docker` (default local),
`--keep-warm DUR` (positive Docker idle TTL, at most 24h), `--portable-resume`
(snapshot provider state before Docker cleanup), and `--context clean` (omit
ambient provider configuration). Without `--keep-warm`, a one-turn process can
exit after its reply; `prompt` wakes it through native provider resume.
Maintained sessions are available for both Claude and Codex. Portable resume is
opt-in and requires Docker; it is separate from keeping the transport warm.

For tool approval requests, add `--permissions restricted --approval-policy
on-request`. Restricted coding defaults to `on-request`; Docker supports both
providers, and qualified Codex and Claude versions also support local execution.
`never` denies requests requiring approval. `--permissions unrestricted` requires
`never`. Omitting both preserves the daemon's provider defaults. These are
provider permission controls, not the managed research execution-policy boundary.
Both providers expose pending approvals in restricted mode.

A pending approval waits 5 minutes, then AgentD declines it. Set
`approval_timeout` on the session (for example `"2h"`, 1s to 24h, no longer
than the session `timeout`) or change the daemon default with
`--approval-timeout` / `AGENTD_APPROVAL_TIMEOUT`. The session event stream
records `approval.requested`, `approval.resolved`, `approval.expired` and
`approval.cancelled`, so clients can follow approvals from `GET /events` or the
WebSocket instead of polling. A decision on an expired approval is refused with
`approval_expired`. See [Native tool consent](docs/execution-policy.md#native-tool-consent).

Questions the agent asks the user (Claude's `AskUserQuestion` tool, Codex
`item/tool/requestUserInput`) are listed by `GET /api/v1/sessions/:id/questions`
and answered with `POST` to the same route. They also appear in the approvals
list with `kind: "question"`, add `question.requested`, `question.answered`,
`question.expired` and `question.cancelled` events, and wait for
`question_timeout` (default: the approval timeout; daemon
`--question-timeout` / `AGENTD_QUESTION_TIMEOUT`). A late answer is refused with
`question_expired`. See [Provider questions](docs/execution-policy.md#provider-questions).

### Provider permissions

Local restricted coding with a confined shell is available for Codex on macOS;
Claude has a separate opt-in file-tools-only mode. Each installed binary must
pass its no-model self-test. After opening its listener,
AgentD measures each provider in a supervised background worker. Startup, capability
requests and admissions never wait for measurement. Capability
`provider_permissions.restricted_local_qualification.state` is `pending`,
`qualified` or `unqualified`; pending is unqualified and restricted local
admissions are refused immediately with `execution_policy_unsupported`.
Executable path, identity or file-metadata changes schedule requalification and
return pending immediately. Unchanged admissions use the cache without running
a provider version command. Probe failures/timeouts and other platforms
remain unsupported. `provider_permissions.restricted_local_agents` lists only
agents qualified with a confined shell (currently Codex).
`provider_permissions.restricted_local_file_tools_agents` separately lists
qualified file-tools-only agents (currently Claude). Routing ordinary restricted
coding work must use the shell-qualified list. `restricted_runtimes` includes
`local` when either list is non-empty. Measured agent/version, UTC
`checked_at`, `qualified` and `state` appear under
`provider_permissions.restricted_local_qualification.agents.codex` and
`.agents.claude`, including `mode: "bash"` or `"file-tools-only"`. The original
top-level Codex fields remain for backwards compatibility; they do not describe
Claude qualification. Existing mode values
remain under `provider_permissions.modes`.

```sh
./agentctl run --provider codex --model '<model>' --cwd "$PWD" \
  --runtime local --permissions restricted --approval-policy on-request \
  'Inspect this project and ask before escalating permissions'
```

Restricted local requires an explicit absolute project directory, outside
AgentD storage and broad home/system roots. Mounts, volumes, lifecycle hooks,
teams, MCP servers and caller provider-config overrides are rejected.
Repositories rooted at `$HOME` have a fail-closed limit: `$HOME` itself cannot
be the work_dir. For a child workspace in such a repository, home-level
instructions are never granted and provider bootstrap can fail before a turn.
Use a dedicated repository root below `$HOME` instead.

Ambient provider settings, hooks, MCP configuration, shell startup settings and daemon
secrets are not inherited. Child processes receive a private HOME, XDG paths,
TMPDIR/TMP/TEMP and CODEX_HOME or CLAUDE_CONFIG_DIR. Only PATH and locale settings are inherited; explicit
API/OAuth credential, locale and proxy grants are validated. Proxy variables
are sensitive and require `secret_grants`, so URL credentials cannot enter
plaintext request manifests.

Codex runs `app-server --listen stdio:// --strict-config` with
`-c default_permissions="agentd-local-v1"` and the selected approval policy.
The generated named profile grants project read/write access, the session's
private shell home, minimal system paths, Homebrew and the provider executable.
Only the exact ancestor `AGENTS.md`/`AGENTS.override.md` files up to the Git root
are additionally readable; traversal stops at the owner home. Shared `/tmp`,
`/private/tmp`, `/var/tmp` and `/private/var/tmp` are explicitly denied. The private
TMP variables point inside the session shell home. Its provider auth/config
directory is explicitly denied to sandboxed commands;
AgentD storage, other sessions, SSH files and unrelated host paths have no read
grant. Network access is disabled, including HTTPS and loopback access. Hosted
web search and alternate host-interaction features are disabled, and shell
environment policy excludes credential grants and proxy secrets.

Native thread start/resume and every turn select
`permissions: "agentd-local-v1"`; bootstrap refuses a provider that does not
confirm that active profile. Legacy `sandbox`/`sandboxPolicy` overrides are
omitted because they can discard read restrictions. Project/ancestor config
layers are marked untrusted, hooks/plugins/MCP apps/multi-agent features are
disabled, login shells are disabled, and approvals go to the user reviewer.
`on-request` exposes escalations through `control.approval.request`; `never`
denies actions requiring approval. Permission-profile expansion requests are
refused; supported command/file requests can receive an explicit decision.
Command and file-change approval requests carry a warning: an approved
escalation runs outside the sandbox on the host for local sessions, or outside
the sandbox in the container for Docker. Expired requests receive a denial
instead of waiting indefinitely.

Copied auth and launch configuration are removed with the isolated launch home
when the process exits, including failed launch and cancellation. Conversation
files and the provider state database stay separate for subsequent generations;
credentials are materialized afresh. Restricted local generations record
`sandbox_profile: "codex-read-confined-v1"`.

Claude currently qualifies in **file-tools-only** mode and cannot execute tests
or other shell commands. It is excluded from `restricted_local_agents` so existing
coding-worker routing does not silently lose shell access. A restricted local
Claude request must explicitly opt in with this request field:

```json
{
  "provider_permissions": {
    "mode": "restricted",
    "approval_policy": "on-request",
    "tools": "file_only"
  }
}
```

Without `tools: "file_only"`, local Claude admission returns
`execution_policy_unsupported` with an error naming the required opt-in. The
provider must also be qualified in one of the local capability lists. The
opt-in is stored in the session request, and the generation's `sandbox_profile`
records the effective mode. `tools` must be omitted for Docker, unrestricted
execution and Codex; unknown values are refused.

Its launch uses
`--restricted --print --tools Read,Glob,Grep,Edit,Write --strict-mcp-config`,
empty MCP config, `--setting-sources ""`, `--safe-mode`, and disabled slash
commands. Bash, PowerShell, code-running tools, web tools, agents and MCP tools
are unavailable. File tools use Claude's restricted working-directory boundary;
no `--add-dir` widens it. Safe mode also disables automatic instruction loading.
This is a provider file-tool boundary, not an OS sandbox around Claude itself.

AgentD writes a private JSON file and passes its path via `--settings`. It sets
`disableAllHooks`, `permissions.blockReadsOutsideWorkingDirectories`, an empty
permission allow list and ask rules for every Edit, Write and Bash call. The
sandbox block sets `enabled: true`, `failIfUnavailable: true`,
`autoAllowBashIfSandboxed: false`, `excludedCommands: []` and
`allowUnsandboxedCommands: false`. Filesystem settings deny reads from `/`,
re-open the project, private home, toolchain paths and exact regular ancestor
AGENTS.md/CLAUDE.md files, and explicitly deny shared temp and provider config.
Write grants cover only the project and private home, with git/config protections.
Network settings have no allowed domains or sockets, deny all domains, and
disable local binding. Bash stays unavailable: these settings are read back,
but their production shell enforcement cannot currently be measured without a
model. A separately constructed Seatbelt profile cannot qualify Bash.

`on-request` uses `--permission-mode default --permission-prompts host` and the
existing `--permission-prompt-tool stdio` approval round trip. Every file write
requires an AgentD decision; `never` uses `dontAsk` and `--permission-prompts none`.
There is no unsandboxed command fallback. Qualification initializes stream JSON,
reads effective settings and permission rules, verifies write asks and denied
command/web/agent tools, tests bypass refusal, and closes stdin without a user
message. Both approval modes must pass. Settings errors, unexpected grants,
managed settings that change the generated restrictions, timeouts and protocol
errors fail closed. This does **not** execute file-read/write, symlink/hardlink,
shared-temp or network probes through Claude tools; those remain unmeasured.
Restricted local generations record `sandbox_profile: "claude-file-tools-only-v1"`.

Caller Skills and Trace configuration are refused for restricted local Claude.
Before a local launch, AgentD removes any interrupted launch home; startup also
removes orphaned `local-home` directories for Claude and Codex while retaining
durable conversation state. Startup cleanup does not follow provider/session
directory symlinks, and launch preparation refuses such storage roots.

To inspect the exact base argv and generated settings without starting Claude:

```sh
scripts/claude-restricted-launch-args --work-dir /absolute/project \
  --home /absolute/private-launch-home --approval-policy on-request
```

The helper prints JSON containing `argv`, `work_dir`, `settings_path` and
`settings`; it does not create files or authenticate. For a manual launch, save
`settings` to `settings_path`, set the private HOME/CLAUDE_CONFIG_DIR and private
XDG/temp environment described above, then run `argv` in `work_dir` with the
stdio approval host attached. `Read`/`Edit` are the effective provider-directory
path denies, including writes; the additional explicit `Write(path)` entry is
accepted but ignored by current Claude. Glob/Grep use Read rules instead of
unsupported separate path-deny entries.

Docker restricted Claude retains its existing flags, settings and stdio approval
transport. Unrestricted local execution also retains its existing behavior.

No model calls are needed to rerun the gated confinement tests:

```sh
AGENTD_RESTRICTED_LOCAL_PROBE=1 go test -v ./pkg/runtime \
  -run '^TestRestrictedLocal(CodexSandboxConfinement|ClaudeNoModelQualification)$' -count=1
```

The Codex probes use synthetic files and `codex sandbox`, covering project access,
ancestor instructions, credential/outside reads, symlink escape, private/shared
temporary paths, direct `apply_patch` writes, and HTTP/HTTPS loopback by name/IP.
A dotted repository subdirectory must also complete initialize/thread-start and
confirm its active profile. No turn or model prompt is sent.
Events and conversation state are durable; live local process reconstruction
after an AgentD restart remains unsupported. Local restrictions do not provide
Docker resource isolation. See the official [Codex permission profiles](https://developers.openai.com/codex/permissions/)
and [Claude CLI reference](https://code.claude.com/docs/en/cli-reference).


Commands are `run`, `status`, `ls`, `since`, `grep`, `wait`, `prompt`, `steer`,
`interrupt`, `cancel`, `terminate`, `resume`, `approvals`, `approve`, `deny`,
`result`, and `mark`. Use `approve ID REQUEST_ID` or `deny ID REQUEST_ID` with an ID from
`approvals ID --json`; preserve JSON quoting for string IDs. `prompt` starts a
follow-up turn; `steer` changes an active turn. Lifecycle/approval commands return
when accepted; use `wait` and output to confirm the effect. Each prompt and
lifecycle invocation is a new operation, including identical text on later turns.
`prompt` also wakes a normally completed session after its provider process
exits, using native provider resume as generation N+1. This works for local and
Docker Claude/Codex sessions without `--keep-warm`. `status --json` exposes
`continuable` and `continuable_reason`. Cancelled, terminated and unrecoverable
sessions reject new work. `resume ID PROMPT` remains explicit recovery of a lost,
nonterminal generation.

### Orchestrator wrappers

agentctl accepts AgentD session IDs. Orchestrators such as PERSIST ship their own
wrapper, e.g. `persistctl`.

A session tagged `managed_by: <name>` refuses direct controls with exit code 2
and points to `<name>ctl`. Reads always work. To take over explicitly, pass
`--force` before the session ID: `agentctl --force prompt ID "continue"`.
After the ID or `--`, `--force` remains literal prompt text.

Before sending a control through another tool, wrappers must explicitly pass
`--as CALLER` (the default and `AGENTD_CALLER` do not satisfy this requirement):
`agentctl mark ID --as CALLER --json` saves the session's current event
sequence as that caller's control mark and returns
`{"session_id":"ID","caller":"CALLER","sequence":42,"previous":null}`.
Then `wait ID --as CALLER` reacts to later events. If the routed control is
rejected, run `agentctl mark ID --as CALLER --restore PREVIOUS --json`, using
`none` for a null previous mark. Restore returns the same shape; `sequence` is
null when the mark is removed. Integer restores must not exceed the current
session head, which is checked through AgentD; `none` can remove a mark offline.
`mark` accepts `--cursor-dir DIR` with the same precedence as `wait`. Wrappers
must pass the same `--cursor-dir` to both commands, or neither.
Explicit marks report storage/API errors; automatic control marks remain best
effort.

Output is compact human text by default; `--json` selects JSON. `since ID`
returns assistant text and tool summaries after its saved sequence, then advances
the cursor only after successful output. A second call with no new events prints
nothing, including in JSON mode. `since ID --raw` returns raw provider records.
`grep ID PATTERN [--type TYPE] --json` searches durable history without moving the
cursor. `result ID` returns a hash-verified structured result when available,
otherwise `{receipt, final_assistant_text}` in JSON mode. The fallback includes
only the latest turn's assistant text, which may be partial or empty after an
interrupt. A maintained session needs to end (idle expiry, cancel, or terminate)
before a terminal receipt exists. This API records administrative termination as
`state=cancelled, reason=terminated`; inspect the reason.

Cursors are independent per caller/session. Set caller identity with `--as NAME`
or `AGENTD_CALLER` (default `agentctl`). `AGENTCTL_CURSOR_DIR` overrides
`~/.agentd/agentctl/cursors`; `--cursor-dir DIR` on `since`/`wait` overrides both.
`wait` keeps its own cursor, so waiting never hides text from `since` (one
caller can do both). Where a wait starts:

- After a control from the same caller (`prompt`, `steer`, `interrupt`,
  `cancel`, `terminate`, `approve`, `deny`, `resume`), it starts at the
  session's last event before that control, so it reacts only to what follows.
  `run` lets its caller's first wait read the new session from the start.
- Otherwise it continues from the caller's last wait.
- A caller new to the session starts at the current end, so old events never
  match.
- In every case, an approval already waiting is reported at once, and so is a
  finished session, unless the caller's latest control may be waking it.

A wait for `done` on a session that is already finished returns at once every
time, so do not use it as a polling delay. A control that AgentD
rejects restores the previous mark. Control marks are best effort and are written to `AGENTCTL_CURSOR_DIR` or the
default directory, not to a `--cursor-dir` given to `wait`. Waits started
before this behavior (older agentctl) begin again at the session's current end.
Environment options are listed in `config.example.env`; the CLI reads process
environment directly, without automatically loading that file.

For passive supervision, run this in Claude Code background Bash or Codex's
background shell, then inspect the exit code when the job wakes:

```sh
./agentctl --as supervisor-ping wait SESSION_ID \
  --until turn_end,approval,error,done --timeout 30m &
# After notification, read output using a different caller cursor:
./agentctl --as supervisor-read since SESSION_ID
```

`wait` follows the durable WebSocket stream and reconnects from its last
contiguous sequence. It prints the triggering event summary. Conditions are
comma-separated; a matching condition deliberately has a nonzero exit code:

| Exit code | Meaning |
| --- | --- |
| `0` | Command succeeded |
| `2` | Usage error |
| `3` | Missing or invalid authentication |
| `4` | Session or resource not found |
| `5` | API or other command failure |
| `6` | Wait timed out |
| `10` | Wait observed `turn_end` |
| `11` | Wait observed `approval` |
| `12` | Wait observed `error` (including an interrupted `turn.failed`) |
| `13` | Wait observed `done` |
| `17` | Wait observed a `stalled` running turn |

`status` and session GET expose `last_event_at` (UTC, nullable before provider
output), `idle_seconds` (seconds since provider stdout, or creation before any
output), `active_subagents`, `running_turn`, and `turn_started_at`. Control
traffic and runtime stderr do not refresh the provider clock. An idle maintained
session has `running_turn=false`. `status` reports approvals as unavailable while
the provider transport is attaching, and keeps the durable status readable.

```sh
./agentctl wait SESSION_ID --until stalled --stall 30s --timeout 5m
# Exit 17 observes silence; it does not stop the provider.
./agentctl since SESSION_ID
./agentctl grep SESSION_ID . --type subagent.tool.call --json
```

`--stall` must be positive when `stalled` is selected; it can be combined with
`turn_end,approval,error,done`. Each new prompt starts a fresh silence window.
Provider keep-alives and account/usage notifications count as provider events;
this measures transport silence, not lack of meaningful progress. A sleeping
tool may therefore remain observable without being classified as stalled.
There is no automatic inactivity cutoff; the wall-clock timeout is unchanged.

Child summaries, tools, progress and boundaries use `subagent.*` event types
and payload tags `subagent_thread_id`, `subagent_path`, and `model`. Codex uses
its exposed agent path; Claude uses its task ID and correlates child tool-use
IDs to that task. Unknown models remain an empty string until exposed by the
provider. Metadata is recovered from durable events; child records never bind
the primary generation identity or complete a parent wait. Claude native
streaming requires a CLI supporting `--forward-subagent-text` (qualified on
2.1.302). Child deltas remain durable as `subagent.content.delta` or
`subagent.provider.delta`, available
through `grep --type` or `since --raw`, and are hidden from default `since`
output, including JSON. Human child summaries are labeled `[sub:<path>]`.

For isolated observability acceptance, run
`python3 scripts/agentctl_observability_bootstrap.py claude` and repeat
with `codex`. This mode starts only AgentD, using private data/config homes, forbidden-root/port guards, connection monitoring,
Docker scoping and teardown. It uses the installed local provider CLIs with
private configuration and no host MCP catalog. Each provider spawns one child;
the harness verifies durable labels/type filtering and a count of `0 → 1 → 0`.
For the 30-second silence proof it starts a 90-second tool, pauses only that
test-owned provider PID (to suppress provider heartbeats), observes exit 17,
then resumes and terminates it. Evidence and cleanup receipts stay under the
ignored `.agentctl-live-test/` directory.

Run `scripts/agentctl-live-test.sh claude` and `scripts/agentctl-live-test.sh codex`
for live acceptance. Each builds the current worktree, starts a separate daemon
on 18091/18092, and writes private evidence under ignored `.agentctl-live-test/`.
The test-only Docker proxy labels containers and scopes daemon recovery/pruning
to that run. Set `AGENTCTL_LIVE_IMAGE_TAG` to select a locally available image
tag instead of the pinned default `2.3.3`; this changes no global Docker tags.
The isolated credential sync reads the existing provider login and caches only
under the private test data directory. The harness neither uses nor reconfigures
the installed launchd daemon or `~/.agentd`, and stops its daemons/containers.
Requirements: Docker, Python 3, Go, local AgentD images, and working provider logins.
Optional overrides: `AGENTCTL_LIVE_TEST_PORT` and `AGENTCTL_LIVE_TEST_MODEL`.

Steering acceptance requires replacement output and completion after the steer
while the original foreground workload's finish marker remains absent.
Run `go test ./pkg/api -run TestActiveDockerSteerAcrossContinuationModes` for
deterministic initial, woken, and warm-turn coverage using native wire fixtures
at the Docker runtime boundary (local subprocesses, no Docker or provider API).
Run `python3 -m unittest discover -s scripts -p 'test_agentctl*.py'` for harness
regressions, including rejection of naturally completed steering workloads.

Install after review (this command is not run by the tests):

```sh
go build -o "$HOME/.local/bin/agentctl" ./cmd/agentctl
```

Restricted Codex sessions may receive an explicit one-session `auth.json` via
the `AGENTD_CODEX_AUTH_JSON` environment grant. The caller must include that
exact name in `secret_grants`. AgentD validates the JSON, writes it only to the
private ephemeral Codex home, removes it from the provider environment, stores
only the grant name, and destroys the file after the terminal receipt. It never
falls back to host Codex credentials for an explicit-policy session.

## External OpenTraces observer

AgentD supports separately installed trace systems through observer protocol
`1.0`. It sends committed immutable events from the durable ledger and stores
per-adapter acknowledgement checkpoints below `~/.agentd/plugins`. OpenTraces
remains responsible for its own schema, bucket, upgrades, privacy tools, and
remote synchronization; AgentD does not embed or mutate them.

Copy [`plugins.example.json`](plugins.example.json) to
`~/.agentd/plugins.json`, set the absolute path to an externally maintained
OpenTraces adapter, and run `chmod 600 ~/.agentd/plugins.json`. See the
[observer protocol](docs/observer-plugin-protocol.md) for the handshake,
event/ack schema, replay rules, failure policies, and adapter boundary.

Create a session with a caller-owned idempotency key:

```sh
agentd_curl -sS http://127.0.0.1:8090/api/v1/sessions \
  -H 'content-type: application/json' \
  -d '{
    "idempotency_key": "job-2026-08-09-001",
    "agent": "claude",
    "runtime": "docker",
    "prompt": "Inspect the repository and report the failing tests"
  }'
```

The first request returns `201`. Repeating the exact request/key returns the same logical session with `200` and never launches a second paid process. Reusing the key with a changed request returns `409 idempotency_conflict`.

### Millisecond warm prompts and portable resume

Follow-up prompts resume completed native Claude/Codex sessions on local and
Docker runtimes using the stored model, permissions, runtime and provider
context. Keeping a Docker process warm is an optional latency optimization:


```json
{
  "idempotency_key": "conversation-001",
  "agent": "codex",
  "runtime": "docker",
  "prompt": "Inspect the failing test",
  "container_lease": {
    "mode": "maintain",
    "idle_ttl": "10m",
    "portable_resume": true
  }
}
```

After the durable `turn.completed` event, send the next turn to
`POST /api/v1/sessions/{session_id}/input` with `kind: "prompt"`. During an
active turn use `kind: "steer"`. Docker and provider bootstrap are absent from
the warm-prompt path; the independent per-turn timeout is reset for each new
prompt. Idle expiry closes the transport and seals that generation's receipt;
a later prompt wakes the next generation. Explicit termination prevents further
continuation. Receipts and diagnostic output remain immutable per generation.
Use `GET /api/v1/sessions/{id}/receipt?generation=N` or `/result?generation=N`
for historical proof; the default selects the active generation. See the
[continuation contract](docs/specs/agentd-durable-streaming/CONTINUATION.md) for
state transitions, schema v4 migration and unavailable-state reasons.

`POST /api/v1/sessions/{session_id}/resume-state` creates a content-addressed
portable snapshot while a maintained session is idle or after it is terminal.
Use `GET` on that path for the latest snapshot, download it from
`GET /api/v1/resume-states/{resume_state_id}`, or upload an `.agentstate` file
to `POST /api/v1/resume-states`. A new Docker call cold-imports it with
`resume_state_id`; its `work_dir`, mounts, and secret grants come from the new
request and may differ from the source host. Portable state contains provider
conversation files and provenance only, not credentials or workspace data.

Stopped AgentD containers are removed at terminal finalization. A supervised
cleanup pass also removes old stopped AgentD-labeled containers left by crashes
or prior releases while preserving named provider-state volumes.

The response includes:

```json
{
  "api_version": "v1",
  "data": {
    "session_id": "...",
    "idempotency_key": "job-2026-08-09-001",
    "agent": "claude",
    "runtime": "docker",
    "state": "running",
    "generation": 1,
    "last_sequence": 0,
    "events_url": "http://.../api/v1/sessions/.../events",
    "event_stream_url": "ws://.../api/v1/ws/sessions/.../events"
  }
}
```

### Replay and live streaming

Page committed events strictly after a sequence:

```sh
agentd_curl -sS 'http://127.0.0.1:8090/api/v1/sessions/SESSION_ID/events?after_sequence=42&limit=100'
```

Continue stored-then-live delivery without a replay/live race:

```sh
websocat 'ws://127.0.0.1:8090/api/v1/ws/sessions/SESSION_ID/events?after_sequence=42'
```

Each event has a stable schema version, ID, session ID, generation, sequence, timestamp, type, stream, derived payload, exact raw bytes (`raw_base64`), and raw SHA-256 hash.

The first WebSocket frame is `stream.ready` and identifies the durable replay boundary. Slow consumers reconnect from their last contiguous sequence; they never block provider ingestion.

### Follow-up, steer, interrupt, cancel, terminate, and resume

Every state-changing control requires its own idempotency key:

```sh
agentd_curl -sS http://127.0.0.1:8090/api/v1/sessions/SESSION_ID/input \
  -H 'content-type: application/json' \
  -d '{"idempotency_key":"input-001","kind":"prompt","text":"Now apply the fix"}'

agentd_curl -sS http://127.0.0.1:8090/api/v1/sessions/SESSION_ID/interrupt \
  -H 'content-type: application/json' \
  -d '{"idempotency_key":"interrupt-001"}'

agentd_curl -sS http://127.0.0.1:8090/api/v1/sessions/SESSION_ID/cancel \
  -H 'content-type: application/json' \
  -d '{"idempotency_key":"cancel-001"}'
```

Cancelling an already-failed session succeeds as a no-op with `already_terminal: true`. Its failed state and immutable receipt remain unchanged.

Administrative forced termination is separate from caller cancellation:

```bash
agentd_curl -sS http://127.0.0.1:8090/api/v1/sessions/SESSION_ID/terminate \
  -H 'content-type: application/json' \
  -d '{"idempotency_key":"terminate-001"}'
```

Both close the logical session, but the immutable receipt/event reason is
`cancelled` or `terminated`, respectively.

`resume` creates generation `N+1` only for an eligible nonterminal session whose prior runtime generation is durably `lost`. Reconnect/replay of an existing generation does not call `resume`.

```sh
agentd_curl -sS http://127.0.0.1:8090/api/v1/sessions/SESSION_ID/resume \
  -H 'content-type: application/json' \
  -H 'Idempotency-Key: resume-001' \
  -d '{"prompt":"Continue after runtime loss"}'
```

Terminal proof is available after completion:

```sh
agentd_curl -sS http://127.0.0.1:8090/api/v1/sessions/SESSION_ID/receipt
```

### CLI attach

```sh
agentd attach SESSION_ID --since 42
```

`--since` is a durable event sequence. `--no-replay` snapshots the current durable tail and shows only later events. Interactive lines become v1 follow-up prompts; `/steer ...` and `/interrupt` use durable controls. Ctrl+C interrupts once and detaches on the second press.

## Named chats

Named chats persist their JSON records and session chain under the AgentD data root. Production Claude/Codex chat spawns use the same durable v1 generation and control ledger as direct sessions.

```sh
agentd chat create project-review --agent claude --runtime docker
agentd chat send project-review 'Review the current branch'
agentd chat attach project-review
agentd chat list
```

## Data layout

AgentD defaults to `~/.agentd`:

```text
~/.agentd/
  agentd.sqlite       durable sessions, generations, events, receipts
  backups/            verified SQLite backup manifests/artifacts
  chats/              named-chat JSON records
  logs/               diagnostic NDJSON mirrors and output hashes
  sessions/           reconstructable materialized session files
  credentials/        AgentD-managed credential copies when enabled
  claude-sessions/    per-session Claude homes
  codex-sessions/     per-session Codex homes
  session-data/       per-session media and outputs
  resume-states/      portable resume bundles
```

The SQLite store is authoritative for v1 replay. Compatibility logs and in-memory replay buffers are not accepted as proof of a complete durable event history.

Never place secret values in durable request metadata. Environment secrets must be explicitly named in `secret_grants`; values are launch-only and excluded from the reconstructable request manifest and logs.

## Session media and files

AgentD preserves media by default. Its event ledger and diagnostic transcripts
replace embedded image, audio, video and document payloads with references to
`session-data/<session-id>/media/<sha256>` under the data root. Identical
payloads in the same session share one file. References carry the media type,
byte length and SHA-256. Claude source blocks use structured references:

```json
{"type":"image","source":{"type":"agentd_media","encoding":"base64","media_type":"image/png","byte_length":48213,"sha256":"sha256:9f2c…","path":"media/9f2c…"}}
```

References inside text use
`agentd-media:media/<sha256>;type=image/png;bytes=48213;sha256=<sha256>`.
Live provider events still carry the original bytes. Existing inline records
remain readable. Provider-owned conversation state and portable resume bundles
keep their native formats so Claude and Codex can resume them. Request
manifests and validated final JSON artifacts also keep their existing format.

Agents can read the session's media files from `$AGENTD_MEDIA_DIR` and write
returnable files to `$AGENTD_OUTPUTS_DIR`. For Docker sessions these are
`/agentd/media` (read-only) and `/agentd/outputs` (writable). Both directories
persist across generations of the same session. Docker's host must see the
daemon's data root at the same path for the bind mounts.

```sh
agentctl files SESSION_ID
agentctl get SESSION_ID reports/result.csv -o result.csv
```

`get` writes bytes to stdout by default. With `-o` it creates a new file.
These routes use the regular AgentD bearer token:

| Method and path | Response |
| --- | --- |
| `GET /api/v1/sessions/{id}/files` | Output paths and byte lengths |
| `GET /api/v1/sessions/{id}/files/{path}` | Bytes for an output file, including nested paths |
| `GET /api/v1/sessions/{id}/media/{sha}` | Original media bytes by lowercase SHA-256, without the `sha256:` prefix |

To enable the 2.6.4 redaction behavior, set `--redact-media` or
`AGENTD_REDACT_MEDIA=true`. New media events and diagnostic logs then store
`agentd_redacted` or `agentd-redacted:` markers. Managed provider homes are
redacted on process exit and portable resume copies are filtered on export.
The setting applies going forward. Backups, existing data, agent-written
outputs, and provider state outside the daemon's control keep their contents.
The offline `-redact-existing-media` command was removed in 2.6.5.

### Discarding one session's media

`agentctl run --runtime docker --discard-media` (API field `discard_media`, off
by default) keeps that session's media only while it runs. The agent can read it
through `AGENTD_MEDIA_DIR` and later turns of a live session work as usual.
Events and diagnostic logs name each payload's SHA-256 with an
`agentd_discarded` or `agentd-discarded:` marker, and the media route returns 404.

When the session ends (completed, failed, cancelled, timed out or lost) AgentD
deletes its media directory, media files in its outputs, media in the managed
provider home and in the Docker provider-state volume, and the container. A
transcript or volume that cannot be cleaned is deleted, so that session cannot
resume. A completed session can still take a prompt, but the model sees text
placeholders instead of the earlier media.

It applies to Claude and Codex, not to the local runtime (those providers write
transcripts AgentD does not own), and not to sessions created from
`resume_session` or `resume_state_id`. A discard session cannot be the source of
`resume_session`. The `--cwd` workspace and other mounts you supply are yours
and are not touched. `GET /api/v1/capabilities` reports support under
`session_media`.

## Session retention and purge

Automatic retention is disabled by default. Set a maximum age, maximum size,
or both. Environment settings override flags.

| Flag | Environment variable | Default |
| --- | --- | --- |
| `--retention-max-age` | `AGENTD_RETENTION_MAX_AGE` | `0` (disabled) |
| `--retention-max-bytes` | `AGENTD_RETENTION_MAX_BYTES` | `0` (disabled) |
| `--retention-interval` | `AGENTD_RETENTION_INTERVAL` | `1h` |
| `--retention-dry-run` | `AGENTD_RETENTION_DRY_RUN` | `false` |

A sweep considers finished sessions, oldest first. Age is time since the
last durable update (use a Go duration, such as `168h`). The size limit
counts stored event bodies, request manifests and session-owned files.
SQLite page overhead, backups and Docker volume contents are outside the
byte accounting. Active sessions, named chat sessions, and resume sources
with remaining descendants are protected. The daemon logs each removal and
logs candidates without deleting when dry-run is enabled.

```sh
agentctl run --provider codex --model MODEL --cwd "$PWD" --tag sample --tag project=demo "Run checks"
agentctl purge --tag project=demo --dry-run
agentctl purge SESSION_ID OTHER_ID --dry-run
agentctl purge --before 7d --dry-run
```

The existing session creation API accepts `"tags":{"sample":"true","project":"demo"}`.
A bare tag selects by key. Use `key=value` for an exact value. The authenticated
`POST /api/v1/sessions/purge` accepts exactly one selector, `ids`, `before`
(RFC 3339) or `tag`, plus `dry_run` and `reclaim` (true by default).
The existing single-session `DELETE /api/v1/sessions/{id}` also accepts
`dry_run` and `reclaim`. Manual age-based purge additionally sweeps orphaned
diagnostic logs and provider homes. Tagged purge and automatic retention
operate on recorded sessions.

## Docker reconstruction

Durable containers are labeled with logical session ID, idempotency key, request hash, generation, agent, image reference, immutable image digest, and sandbox-profile version.

During startup AgentD:

1. discovers running and stopped labeled containers;
2. rejects duplicate generation claims as `indeterminate`;
3. reattaches the exact expected generation;
4. reconciles the retained native output prefix against committed event hashes;
5. marks confirmed missing generations `lost`; and
6. reconstructs a pre-commit container only when every durable admission label matches.

`docker wait` must agree with inspected container state before terminal proof is trusted. Proven policy-limited OOM kills are recorded as typed `resource_limit_exceeded` failures with exit 137 and `SIGKILL`. Ambiguous recovery is explicit `indeterminate`—AgentD does not silently restart paid work.

Controlled shutdown closes admission first, drains bounded local work, and preserves active Docker generations for the next daemon to reconstruct.

The authenticated capability response makes this boundary machine-readable as
`recovery.version: "1.0"`. `daemon_restart` is `docker_only` only when durable
replay and Docker reconstruction are both available; `supported_runtimes` then
contains only `docker`, while `local` is listed in `unsupported_runtimes`.
Without that full proof surface, recovery advertises `unsupported`. Callers
must gate restart-recoverable work on this versioned object rather than infer
support from the general runtime list or replay persistence.

## Development and qualification

```sh
go test ./...
go test -race ./...
go vet ./...
```

Run the deterministic 30-session process-boundary scenario:

```sh
go test -tags='e2e concurrency' -timeout=300s ./pkg/e2e \
  -run TestConcurrency_30Sessions -count=1 -v
```

The scenario requires exactly 30 completed durable receipts and retains a
private `0700` run directory under `.artifacts/concurrency/` containing the
redacted environment, per-session results, process/FD/RSS/latency samples, and
`0600` daemon log. Set `AGENTRUNTIME_CONCURRENCY_ARTIFACT_DIR` to choose a
different private artifact directory.

Session diagnostic logs are non-canonical mirrors: canonical events and replay
remain byte-exact. Diagnostics default to enabled with seven-day retention,
owner-only `0700` directories / `0600` files, and prompt/credential redaction.
Configure once at startup with either CLI flags or higher-priority environment
variables:

```sh
agentd --diagnostic-logs=false
agentd --diagnostic-log-retention=24h
AGENTD_DIAGNOSTIC_LOGS=true AGENTD_DIAGNOSTIC_LOG_RETENTION=168h agentd
```

A retention of `0` keeps diagnostic files indefinitely. Disabling diagnostics
creates no session log directory or file. The durable event ledger, results,
receipts, and replay contract are unaffected.

### Provider CLI auto-update

Docker sessions run Claude Code and Codex from AgentD's agent images. By
default the daemon checks the npm registry every 6 hours (first check one
minute after startup). When a newer CLI is out, it builds an overlay on the
release image, tagged with the CLI versions it carries
(`agentruntime-agent-claude:2.6.3-cc2.1.340`,
`agentruntime-agent:2.6.3-cc2.1.340-cx0.175.0`), runs `claude --version` /
`codex --version` in it without a network, and only then starts new sessions
from it. Running sessions are never moved or interrupted. An overlay that no
container or unfinished session has used for an hour after it was replaced is
pruned; only overlays built on this daemon's image repositories are touched. If
the registry, the build or the smoke test fails for a provider, that provider's
sessions stay on their current image and the failure is reported; the other
providers still update. Prereleases are never installed automatically.

Pins keep the Dockerfile versions:

```sh
agentd --cli-pin=all                 # or --cli-auto-update=false: no checks, no builds
agentd --cli-pin=claude-code         # keep Claude Code, update Codex
agentd --cli-update-interval=12h
AGENTD_CLI_PIN=codex AGENTD_CLI_UPDATE_INTERVAL=24h agentd
```

`GET /api/v1/capabilities` reports it under `data.cli_updates`: `auto_update`,
`pinned`, `interval`, `last_check_at`, `next_check_at`, `last_result`
(`never`, `disabled`, `current`, `updated`, `partial` or `failed`), `last_error`, the
`images` new sessions use, and per CLI `in_use`, `release` and `latest`
versions. Updates, failures and prunes are written to the daemon log and to
`{dataDir}/cli-updates.jsonl`. Building needs registry access from Docker and,
on Linux, a daemon user in the `docker` group, as for running sessions. Cursor
is listed as unsupported: AgentD has no Cursor provider.

Prove that the installed artifact is the exact release under qualification:

```sh
agentd --build-info
agentd --require-build '2.1.0@FULL_RELEASE_COMMIT_SHA'
```

The second command exits nonzero for a version mismatch, commit mismatch, or an
artifact without verifiable source identity. Release builds inject both values;
capabilities expose the same pair to remote callers.

Run the direct Docker attach/reconnect proof:

```sh
AGENTRUNTIME_DOCKER_INTEGRATION=1 \
AGENTRUNTIME_DOCKER_TEST_IMAGE=alpine:3.20 \
go test ./pkg/runtime \
  -run TestDockerDirectAttach_ReconnectsStdinAndRecoversOrderedOutput \
  -count=1 -v
```

The canonical implementation tracker is [docs/specs/agentd-durable-streaming/TASKS.md](docs/specs/agentd-durable-streaming/TASKS.md). The direct-native transport decision is documented in [ADR-001](docs/specs/agentd-durable-streaming/ADR-001-native-docker-transport.md).

## Compatibility status

The execution sidecar and its port/health/WebSocket protocol are gone. The CLI attach/dispatch flows, TUI, embedded dashboard, typed Go client, and chat history use durable v1 sequences. The typed client covers dispatch, list/inspect, replay/raw streaming, prompt/steer, interrupt, cancel, terminate, lost-generation resume, portable state transfer, and immutable receipts. Unversioned session, byte-log, and bidirectional bridge routes have been removed. Pre-v1 chat NDJSON remains read-only and is explicitly reported as unverified legacy history.

AgentD's private v1 HTTP and WebSocket surfaces require the token stored below
its data root. The health-only public surface contains no session or credential
data. Non-loopback binding is explicit and does not weaken authentication.

## License

MIT. See [LICENSE](LICENSE).
