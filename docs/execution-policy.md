# Execution policy

AgentD's execution policy is a versioned, canonical authority grant. The
canonical JSON is covered by `effective_policy_sha256`; callers should compare
the returned policy and hash with the request they approved before dispatch.

## Supported versions

- `2.0` is the AgentD 2.2.0 compatibility profile. Its resource ceilings are
  fixed and implicit: 2 GiB memory, 2 CPU cores, 256 PIDs, and 1,024 open files.
- `2.1` adds a hash-covered `resources` object. Omitting the object
  canonicalizes it to the defaults below. A caller may request a tighter value
  within the advertised range but cannot widen AgentD's maximum.

Both versions accept the additive, hash-covered `egress_diagnostics` boolean.
It defaults to `false`. When a caller opts in and daemon diagnostics are
enabled, AgentD retains only UTC timestamps and attempted HTTPS CONNECT host
names in the private diagnostic directory; request payloads and headers never
enter this record. The ordinary diagnostic retention/disable controls and
`0700`/`0600` modes apply. The effective policy returned with the session shows
whether the mode was enabled.

```json
{
  "resources": {
    "memory_bytes": 2147483648,
    "cpu_cores": 2,
    "pids": 256,
    "open_files": 1024
  }
}
```

| Limit | Minimum | Default / maximum | Docker enforcement |
| --- | ---: | ---: | --- |
| Memory | 67,108,864 bytes | 2,147,483,648 bytes | cgroup hard limit (`--memory`) |
| CPU | 0.1 cores | 2 cores | cgroup quota (`--cpus`) |
| PIDs | 16 | 256 | cgroup process limit (`--pids-limit`) |
| Open files | 64 | 1,024 | soft and hard `RLIMIT_NOFILE` (`--ulimit`) |

Zero, negative, non-finite, below-minimum, or above-maximum values fail before
session admission with the stable `resource_limit_exceeded` error. Restricted
requests cannot use the legacy `container.memory` or `container.cpus` fields to
bypass the policy.

Docker OOM proof (`OOMKilled=true`) produces a typed
`session.resource_limit_exceeded` terminal event and an exit result with
`FailureReason=resource_limit_exceeded`. The retained terminal receipt contract
does not change: the receipt remains `state=failed, reason=failed`, with exit
code 137 and `SIGKILL` proof. CPU quota is throttling rather than a terminal
breach; PID and FD exhaustion are synchronously refused by the kernel to the
provider process.

The authenticated `/api/v1/capabilities` response is the source of truth for
supported policy versions, defaults, minimums, maximums, and the stable breach
code. Its egress section also advertises the diagnostic policy field, default,
and retained record fields.

## Native tool consent

Pending provider requests are available through authenticated
`GET /api/v1/sessions/:id/approvals`. An explicit decision is submitted through
`POST /api/v1/sessions/:id/approvals` with the exact provider request ID.

Codex MCP tool consent can be accepted only when its metadata identifies
`mcp_tool_call`, its mode is `form`, and its object schema has empty properties
and no required fields. Acceptance returns the provider's required empty
content object. Data-entry and URL forms remain unsupported for acceptance;
they may be declined or cancelled. Requests are never approved automatically,
and a decision cannot be replayed after it has been sent.

### Approval timeout

A pending request waits for a decision for the session's approval timeout, then
AgentD sends the provider the same decline a human `decline` sends (Claude
`behavior: deny`; Codex `decision: decline`, `action: decline` for MCP
elicitation, an RPC error for permission requests).

- Daemon default: `--approval-timeout` or `AGENTD_APPROVAL_TIMEOUT` (Go
  duration), default `5m`.
- Per session: `approval_timeout` in the session request, beside `timeout`.
  Omitted uses the daemon default.
- Bounds: `1s` to `24h`. An explicit `approval_timeout` longer than the
  session's `timeout` is rejected with `invalid_argument`, because the session
  timeout stops the provider while it waits. To let a request wait until the
  session ends, set both to the same value. The daemon default is not checked
  against each session's `timeout`; the session timeout still applies.
- The session `timeout` is not paused while a request waits. For a session
  without a maintained lease it runs from the start of the generation; with a
  maintained lease it runs per turn.
- `GET /api/v1/capabilities` reports `approvals`: `request_field`,
  `default_timeout`, `minimum_timeout`, `maximum_timeout`, `bounded_by`,
  `events`, `expired_code`, `decision_actor` and `questions`.

```json
{
  "idempotency_key": "flow-run-42",
  "agent": "claude",
  "runtime": "docker",
  "prompt": "Apply the migration",
  "timeout": "8h",
  "approval_timeout": "4h",
  "provider_permissions": {"mode": "restricted", "approval_policy": "on-request"}
}
```

Each listed approval in `GET /api/v1/sessions/:id/approvals` carries
`kind` (`approval`, or `question`: see [Provider questions](#provider-questions)),
`requested_at`, `expires_at` and `timeout` next to the existing fields. A
decision (`POST /api/v1/sessions/:id/approvals`) may add `actor`, printable
text of at most 128 bytes, which AgentD repeats in `approval.resolved`. A
decision on a request that already expired returns `409` with code
`approval_expired` and says whether the decline reached the provider; one on a
cancelled request returns `409 invalid_state`.

What limits a wait: static inspection of Claude Code 2.1.353 and Codex 0.177.3
found no timeout setting or deadline field for Claude `can_use_tool` or Codex
`item/*/requestApproval`, so AgentD's approval timeout and the session
`timeout` are the limits AgentD knows of. An MCP elicitation that an MCP server
raises inside a tool call can also be ended first by that tool call's own
timeout (Codex `tool_timeout_sec`). These ceilings were not exercised against a
live provider.

### Approval events

AgentD appends its own events for each request on the `control` stream,
through the session's sequence, so `GET /api/v1/sessions/:id/events` replay and
the WebSocket carry them like every other event. They follow the provider's own
`control.approval.request` record and are written at most once per request and
generation, with at most one of `resolved`, `expired` and `cancelled`.

| Type | When | Payload beyond `request_id`, `method`, `provider` |
| --- | --- | --- |
| `approval.requested` | AgentD starts the approval clock | `kind` (`approval` or `question`), `requested_at`, `expires_at`, `timeout`, `can_accept`, `warning`, `summary` |
| `approval.resolved` | a client decision left the pending set | `decision`, `decided_by: "client"`, `actor`, `delivery_unknown` |
| `approval.expired` | nobody answered in time | `decision: "decline"`, `decided_by: "agentd"`, `reason: "timeout"`, `provider_notified`, `expires_at`, `timeout` |
| `approval.cancelled` | the provider withdrew it, exited, or was not reattached after a restart | `reason`: `provider_withdrew`, `session_ended` or `agentd_restarted` |

`summary` copies only named string fields, each cut to 512 bytes
(`truncated: true` when cut): `tool_name`, `tool_use_id`, `command`,
`description`, `file_path` and the names, never the values, of a Claude tool's
other input fields (`input_keys`); for Codex `item_id`, `command`, `cwd`,
`reason`, `file_path` (`grantRoot`), `server_name`, `message` and `mode`. The
provider's full request stays in its `control.approval.request` event.
`delivery_unknown: true` means the decision left the pending set but AgentD
cannot prove it reached the provider (the write failed, input closed while the
decision waited to write, or its delivery proof could not be stored); the same decision is refused with `503 indeterminate`
rather than sent twice. `provider_notified: false` means the decline could not be written; AgentD then
stops the provider rather than leave it waiting. `control.approval.requested`
and `control.approval.dispatched` remain the idempotency and delivery record of
a client decision.

Provider withdrawals are Claude `control_cancel_request` and Codex
`serverRequest/resolved` for a request still pending. A withdrawn or ended
request is no longer listed, and a reattached Docker provider's replay of a
request that already ended does not list it again.

Every `approval.requested` ends in exactly one outcome:

- AgentD's events follow the provider record that opened the request: a new
  request is neither listed nor expired until that record and
  `approval.requested` are stored. If storing the provider record fails, the
  request is still listed, answered or declined at its timeout, and its
  `approval.requested` and outcome are still recorded when the store accepts
  them; only the provider record before them is missing.
- A decision is refused before AgentD claims the request (not pending, invalid
  answers) with `409` or `400`, and the request stays pending. Once claimed,
  any failure records `approval.resolved` with `delivery_unknown: true`.
- Listing (`GET .../approvals`) never ends a request. Only the expiry worker
  declines, and the provider's exit waits for it, so `approval.expired` lands
  before the session's terminal event.
- A decision that races the expiry is refused with `409 approval_expired`, also
  while AgentD's decline is still being written.
- After a daemon restart, a generation that is not reattached (a local
  provider, a Docker container that is gone, or a failed recovery) gets
  `approval.cancelled` with reason `agentd_restarted` for each open request, or
  `approval.resolved` when the decision was delivered before the restart.
  Nothing is recorded after a generation's terminal event, and a generation
  that already ended is left as it is. Each session is reconciled on its own
  deadline, so a long event history does not hold up the others.
- A reattached Docker generation keeps each open request's recorded clock
  (`requested_at`, `expires_at`), so the listing agrees with
  `approval.requested`; requests that already ended are not reopened or
  declined again when Docker replays the provider's output. An open request
  the provider does not repeat is still declined when its clock runs out.

## Provider questions

Both providers can stop and ask the user a question. AgentD treats a question
as a pending request of `kind: "question"`: it is in the approvals list, has
the `approval.*` events above, and also has its own `question.*` events and
route.

| Provider | How it asks | How AgentD answers |
| --- | --- | --- |
| Claude Code | the `AskUserQuestion` tool, sent as a `can_use_tool` control request (questions in `input.questions`, each with `header`, `options` and `multiSelect`) | allows the tool with its input plus `answers`, keyed by question text; multi-select labels are joined with `, ` |
| Codex | `item/tool/requestUserInput` (experimental; available in Codex's plan mode, or with the `default_mode_request_user_input` feature) | `{"answers": {"<question id>": {"answers": [...]}}}` |

Before 2.6.8 a Claude question was a plain approval: `accept` let the tool run
with no answers and `decline` denied it. That still works unchanged through
the approvals route. A Codex question was not handled at all and waited until
the session timeout. AgentD does not receive MCP elicitations from Claude
Code (it does not declare that it answers them); Codex MCP elicitations stay
approvals.

`GET /api/v1/sessions/:id/questions` lists pending questions with
`request_id`, `method`, `requested_at`, `expires_at`, `timeout` and
`questions` (`id`, `header`, `question`, `options` with `label` and
`description`, `multi_select`, `allow_other`, `secret`). Claude question ids
are positions (`"1"`, `"2"`); Codex ids are its own.

```json
POST /api/v1/sessions/:id/questions
{"request_id": "toolu_01", "idempotency_key": "flow-42", "answers": {"1": ["Postgres"]}, "actor": "dana"}
```

Send either `answers` or `decision` (`decline` or `cancel`). Each answered
question takes 1 to 32 answers of at most 4096 bytes (64 KiB in all), one
unless it is multi-select, and only option labels unless `allow_other` is true.
The same answers again return `200` with `idempotent: true`; different answers
to an answered question return `409`. A decline sends Claude a deny and Codex
an empty answer set.

`question_timeout` (per session, 1s to 24h, no longer than `timeout`) sets how
long a question waits; the daemon default is `--question-timeout` or
`AGENTD_QUESTION_TIMEOUT`. With neither, a question uses the session's approval
timeout, as in 2.6.7. It is a separate setting because approvals are often
decided by a policy client in seconds while a question waits for a person to
write an answer. When it runs out AgentD sends the decline; a later answer is
refused with `409 question_expired` (`409 approval_expired` through the
approvals route).

| Type | When | Payload beyond `request_id`, `method`, `provider` |
| --- | --- | --- |
| `question.requested` | after `approval.requested` | `requested_at`, `expires_at`, `timeout`, `questions`, `truncated` |
| `question.answered` | a client answer, decline or cancel left the pending set | `decision` (`answer`, `accept`, `decline`, `cancel`), `decided_by: "client"`, `actor`, `answers`, `delivery_unknown` |
| `question.expired` | nobody answered in time | as `approval.expired` |
| `question.cancelled` | withdrawn, provider exited, or not reattached | `reason` as `approval.cancelled` |

Each comes after its `approval.*` counterpart and follows the same
exactly-one-outcome rules. `questions` keeps at most 16 questions with 32
options, each string cut to 512 bytes. `answers` is cut the same way and never
contains the answer to a `secret` question (its id maps to an empty list). The
control record identifies the answers only by `answers_hmac`, an HMAC-SHA256
under a key kept in the data directory (`question-answer.key`, mode 0600) and
never in the store or its events, so a short secret cannot be recovered by
testing guesses against it. The same answers retried after a restart still
match. If the key file cannot be read or created, AgentD logs it and uses a key
for that run only; a retry after a restart is then refused as already answered
instead of returning `200`.

`secret` comes from Codex (`isSecret`); Claude questions have no secret flag.
AgentD's own events leave secret answers out, but the provider's records, which
AgentD stores verbatim, are not filtered: Claude Code's tool result for
`AskUserQuestion` repeats each answer as text, Codex 0.177 can report tool
output in a `functionCallOutput` item (not checked for `requestUserInput`), and
either model may repeat an answer in its reply. Do not use a question to
collect a value that must never be stored. `GET
/api/v1/capabilities` reports `questions` (`request_field`, `default_timeout`,
`inherits_from`, bounds, `events`, `expired_code`, `answer_route`,
`providers`) and `approvals.questions: true`. `agentctl wait --until approval`
wakes for questions through their `approval.requested`; `since` and `wait`
show `question.*` events in one line.

## Coding provider permissions

`provider_permissions` selects provider-native coding controls. It is not the
managed research boundary and does not replace `execution_policy`. Restricted
Docker coding can add an egress allowlist:

```json
{
  "provider_permissions": {
    "mode": "restricted",
    "approval_policy": "on-request",
    "egress_allowlist": ["github.com", "registry.npmjs.org"],
    "egress_diagnostics": false
  }
}
```

- `egress_allowlist` lists at most 64 exact lowercase public DNS hosts. Entries must be
  unique and non-empty, with at least two labels and a top-level label that starts with a
  letter. No scheme, port, path, wildcard, leading dot, IP literal, underscore, or local or
  internal name (`localhost`, `*.localhost`, `*.local`, `*.internal`, `*.arpa`,
  `host.docker.internal`, `host-gateway`) is accepted. An invalid list fails admission with
  `execution_policy_unsupported`.
- A non-empty list in restricted Docker mode runs the session on a
  session-private, default-deny policy network. The proxy permits exactly the
  listed hosts plus the selected provider's API endpoints. AgentD adds those
  endpoints itself (`api.anthropic.com` for Claude; `auth.openai.com` and
  `chatgpt.com` for Codex, as advertised in `egress_policy.provider_endpoints`),
  so callers list only additional hosts. The session cannot choose another
  network.
- After admission, Spawn preflights every effective host through the proxy before the
  provider starts, under one 60-second budget. An unreachable host fails the session with
  `egress_preflight_failed` and names the host.
- `egress_diagnostics` (default `false`) retains only UTC timestamps and
  attempted CONNECT host names, under the same retention and file-mode rules as
  execution policy. It requires a non-empty `egress_allowlist`. A denied host
  surfaces as `egress_denied`, naming the host. Records are read after the session
  ends once two consecutive reads of the proxy log agree, within a 3-second window.
  Retention is best-effort: a record still in flight after that window is not kept.
- Omitted or empty `egress_allowlist` keeps the existing restricted behavior on
  the default Docker network.
- Rejected: `egress_allowlist` or `egress_diagnostics` with
  `mode: "unrestricted"`, with the local runtime, or `egress_diagnostics`
  without a non-empty allowlist. Combining `provider_permissions` with
  `execution_policy` remains rejected.
- The proxy refuses private, loopback, link-local and reserved destinations
  (`10.0.0.0/8`, `100.64.0.0/10`, `172.16.0.0/12`, `192.168.0.0/16`,
  `169.254.0.0/16`, `127.0.0.0/8`, `224.0.0.0/4`, `::1/128`, `fc00::/7`,
  `fe80::/10` and the rest of the list in the rendered configuration) before any
  allow rule. An allowlisted name that resolves to one of these is still refused.
- Unlike provider permissions, an execution policy does not add provider
  endpoints. Its `egress_allowlist` must name them explicitly, and each must be a
  managed endpoint for the agent.

Gate on `GET /api/v1/capabilities` before submitting:
`provider_permissions.egress_allowlist` and `provider_permissions.egress_diagnostics`
advertise support. `egress_policy.policy_fields` lists
`execution_policy.egress_allowlist` and `provider_permissions.egress_allowlist`.
`egress_policy.diagnostic_policy_fields` lists the matching diagnostic fields.
The original `policy_field` and `diagnostic_policy_field` strings are unchanged.
Session views carry `provider_egress` for any session with an egress grant:
`source`, `caller_hosts` (what the caller named), `effective_hosts` (including
provider endpoints), `egress_diagnostics` and `policy_hash`.


### Exact coding tool inventory

Restricted Docker Claude accepts `provider_permissions.allowed_tools` and
`denied_tools`, containing exact built-in names (for example `Read`, `Write`,
`Bash`). Omitted `allowed_tools` preserves the default inventory; `[]` disables
all built-in tools. Deny takes precedence over allow. Each list is limited to
128 unique names of at most 128 characters. Permission expressions, wildcards,
commas, empty names and `default` are rejected. These inventory controls do not
preapprove tool calls: `approval_policy` continues to govern approvals.

```json
{
  "agent": "claude",
  "runtime": "docker",
  "work_dir": "/absolute/project",
  "provider_permissions": {
    "mode": "restricted",
    "approval_policy": "on-request",
    "allowed_tools": ["Read", "Glob", "Grep", "Write"],
    "denied_tools": ["Write"]
  }
}
```

The provider launches with an exact `--tools` inventory and `--disallowedTools`,
strict empty MCP configuration, disabled slash commands and safe mode. Combining
this grant with caller MCP configuration or `claude.allowed_tools` preapproval
rules is rejected. Capability `provider_permissions.tool_policy_agents` currently
contains `claude`. Codex, local and unrestricted requests with these controls fail
with `execution_policy_unsupported`; arbitrary Codex tool lists are not qualified.
An empty deny list alone has no effect. Tool names are provider inventory controls,
not an OS filesystem boundary: allowing Bash still permits shell file operations.
Docker host mounts remain the host write boundary.

Approvals use `/api/v1/sessions/{id}/approvals`: an exact pending request ID,
session scope, decision and idempotency key are required. Prior approval records
never recreate consent after transport recovery. A cancelled queued write sends
nothing. Cancellation during a blocked write closes stdin, marks the transport
closed, and returns the context error; the possibly partial input is not retried.
