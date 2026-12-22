# Changelog

All notable changes to agentruntime are documented in this file.

## [Unreleased]

## [2.6.8] - 2026-12-21

- Provider questions are first-class. Claude's `AskUserQuestion` tool and Codex `item/tool/requestUserInput` are listed by `GET /api/v1/sessions/:id/questions` and answered with `POST` to the same route (`answers` keyed by question id, or `decision` `decline`/`cancel`). A Codex question used to get no answer and wait until the session timeout; a Claude question could only be allowed without answers or denied.
- Questions also appear in `GET /approvals` with `kind: "question"` and keep their `approval.*` events. The stream adds `question.requested` (bounded questions and options), `question.answered` (decision, actor, bounded answers; never the answer to a Codex secret question, though the provider's own records, stored verbatim, can repeat it), `question.expired` and `question.cancelled`, replayed by `GET /events` and streamed on the WebSocket.
- Question timeout: `question_timeout` per session (1s to 24h, no longer than `timeout`), daemon default `--question-timeout` / `AGENTD_QUESTION_TIMEOUT`. Unset, a question uses the session's approval timeout, as before. A late answer is refused with `409 question_expired`. Capabilities report `questions` and `approvals.questions`.
- Every `approval.requested` now ends in exactly one outcome. After a restart, open requests of a generation that is not reattached are cancelled with reason `agentd_restarted` (or resolved, when the decision was delivered before the restart). A reattached Docker generation keeps each request's recorded clock and no longer declines again a replayed request that was already answered. Restart recovery gives each session its own deadline and records nothing after a generation's terminal event.
- A decision that races the expiry returns `409 approval_expired`, also while the decline is being written, instead of `503` "delivery unknown" or "request is not pending". A decision whose delivery is unknown now records `approval.resolved` with `delivery_unknown: true`, including one that claimed the request and then found input closed. A decision refused before the claim records nothing and the request stays pending.
- `GET /approvals` no longer declines expired requests itself, so `approval.expired` can no longer land after the session's terminal event. AgentD's events for a request follow the provider record that opened it. If that record cannot be stored, the request is still listed and still declined at its timeout, as in 2.6.7.
- A question answer's control record carries `answers_hmac`, an HMAC-SHA256 under a key in the data directory (`question-answer.key`, 0600), not a digest of the answers that a short secret could be recovered from.
- `agentctl since` and `wait` show `question.*` events; the wait notice says "waiting for an answer" when only questions are pending.
- Changed for existing clients: listed approvals carry `kind`; a Codex question now appears in `GET /approvals` (`can_accept: false`, so it can be declined there but answered only through the questions route) and gets `approval.*` events; a decision that loses the race with expiry returns `409 approval_expired` where it used to return `503 indeterminate` or `409 invalid_state`; a new request is listed once its provider record is stored (or storing it failed), not before; a decision the transport refuses before claiming the request (not pending, invalid answers) returns `409 invalid_state` or `400` where it used to return `503 indeterminate`.

## [2.6.7] - 2026-12-21

- Approval timeout is configurable. The daemon default stays 5 minutes and can be set with `--approval-timeout` or `AGENTD_APPROVAL_TIMEOUT`; a session can set `approval_timeout` (1s to 24h, no longer than its `timeout`). Listed approvals carry `requested_at`, `expires_at` and `timeout`. Capabilities report `approvals`.
- The session event stream records `approval.requested` (bounded summary, `expires_at`, `can_accept`, `warning`), `approval.resolved` (decision, optional caller-supplied `actor`), `approval.expired` (the decline AgentD sent and whether it was delivered) and `approval.cancelled` (`provider_withdrew` or `session_ended`). They replay from `GET /events` and stream over the WebSocket.
- Changed for existing clients: a decision on an expired approval used to return `409 invalid_state` and now returns `409 approval_expired`; a decision on a request the provider already withdrew used to return 202 and now returns `409 invalid_state`.
- A decision on an expired approval is refused with `409 approval_expired`. Provider withdrawals (Claude `control_cancel_request`, Codex `serverRequest/resolved`) remove the request instead of leaving it to expire, and a reattached Docker provider's replay of an ended request is no longer listed.
- Session finalization waits for a control already in flight, so a decision's durable events are kept when the provider exits right after it.
- `agentctl wait --until approval` wakes on `approval.requested`, and no longer on Claude control requests that are not tool approvals. `since` and `wait` show approval events in one line, and the pending-approval notice gives the soonest expiry.

## [2.6.6] - 2026-12-07

- Adds opt-in `agentctl run --discard-media` (API `discard_media`) for Docker Claude and Codex sessions: media is usable while the session runs, stored events and logs keep only discarded markers, and AgentD deletes its copies, including the provider-state volume, when the session ends. Capabilities report `session_media`. Nothing changes without the flag.

## [2.6.5] - 2026-12-05

- Reverses the 2.6.4 redaction default. Media is preserved unless the operator enables `--redact-media` or sets `AGENTD_REDACT_MEDIA=true`.
- Stores media once per session by SHA-256 and references it in new durable events and diagnostic logs. Existing inline records remain readable. An authenticated media route serves the original bytes, and later turns can read them through `AGENTD_MEDIA_DIR`.
- Provides `AGENTD_OUTPUTS_DIR` for agent-written results, with Docker bind mounts, authenticated file listing and downloads, and `agentctl files` and `agentctl get`.
- Adds repeatable `agentctl run --tag`, `agentctl purge --tag`, and opt-in automatic retention of finished sessions by age or measured storage size. Manual purge and automatic retention support dry runs.
- Removes the offline `-redact-existing-media` strip tool.

## [2.6.4] - 2026-12-05

- Media redaction, on by default (`--redact-media`, env `AGENTD_REDACT_MEDIA`).
  AgentD no longer stores image, audio, video or PDF payloads in either
  direction. Claude `image`/`document` blocks with a base64 `source` (including
  inside `tool_result`), `base64` fields, `data:` URLs (Codex `input_image`
  and others) and long base64 runs that decode to media are replaced by a
  marker that keeps the block type, media type, byte length and sha256, for
  example `"source":{"type":"agentd_redacted","media_type":"image/png",
  "byte_length":48213,"sha256":"sha256:…"}` or the string
  `agentd-redacted:image/png;bytes=48213;sha256=…`. This covers durable events
  (raw, payload, control and terminal records), the activity/replay views built
  from them, observer plugins and diagnostic NDJSON logs. Live subscribers
  still receive each record exactly as the provider produced it; only what is
  stored changes. Records without media are stored byte for byte as before.
- Provider transcripts: AgentD-managed provider homes
  (`{dataDir}/claude-sessions/<id>`, `{dataDir}/codex-sessions/<id>`) are
  redacted in place when each provider process exits, before the session is
  marked complete, through directory-relative calls that never follow a
  symlink the agent may have planted; ownership and hard links are kept;
  media blocks become provider-valid text placeholders so
  continuation and resume still work, and stored media files (for example
  image caches) are deleted. Docker sessions already remove these directories
  at the end of the container. Portable resume bundles are redacted on copy-out.
- Session purge. `DELETE /api/v1/sessions/{id}` (`?dry_run=true`,
  `?reclaim=false`) and `POST /api/v1/sessions/purge` (`{"ids":[…]}` or
  `{"before":"RFC3339"}`, plus `dry_run` and `reclaim`) remove every stored
  trace of terminal sessions: durable events, generations, receipts and the
  session row, diagnostic logs, provider homes, observer checkpoints, portable
  resume bundles, AgentD-labeled containers and the session's AgentD-labeled
  persist volume. Live sessions, sessions a named chat references and ancestors
  of a resumed session that is not purged with them are refused (409 for the
  single form, `conflict` per session in bulk); a session whose runtime is not
  configured is kept and reported `failed`. Paths come from AgentD's own
  records, never from the request. `before` also sweeps
  orphaned logs and provider homes with no durable record. Afterwards the
  database is vacuumed when idle (otherwise incremental vacuum and a WAL
  truncate); `secure_delete` is now on, so freed pages are zeroed. Both routes
  require the bearer token. `agentctl purge ID... | --before TIME
  [--dry-run] [--no-reclaim]` drives the bulk route.
- `agentd -redact-existing-media [-data-dir DIR]` rewrites data stored before
  2.6.4 into marker form (database, logs, provider homes, resume bundles),
  vacuums the database and prints a JSON report. It refuses to run while any
  agentd uses the data directory. `backups/` snapshots and Docker persist
  volumes are listed, not changed: purge or delete them.
- Durable store schema v5: events and receipts stay append-only; purge and the
  media rewrite are allowed only inside a single transaction that authorizes
  one session. The daemon holds a shared lock on `{dataDir}/agentd.lock`.

## [2.6.3] - 2026-12-05

- Keep the provider CLIs in the Docker images current. Every 6 hours (from one
  minute after startup) AgentD reads the npm `latest` versions of
  `@anthropic-ai/claude-code` and `@openai/codex`. When one is newer than the
  Dockerfile pin, it builds an overlay on the release image with the newer CLI,
  tagged with the versions it carries (for example
  `agentruntime-agent-claude:2.6.3-cc2.1.340`), runs each CLI's `--version` in
  the new image with no network, and only then points new sessions at it.
  Running sessions keep the image they started on. Builds use a candidate tag
  that is promoted only after the smoke test, so a failed attempt never touches
  an image in use. Overlays built on this daemon's image repositories are
  pruned once no container or unfinished session has used them for an hour
  after they were replaced. A failed registry check, build or smoke test keeps
  that provider on its current image and is reported (`partial` when other
  providers updated). Prereleases are never installed automatically.
  Overlays keep the release image's version stamp, so release admission still
  applies, and they are re-applied after a restart only if they were built on
  the current release image.
- Pin to turn it off: `--cli-auto-update=false` or `--cli-pin=all` for every
  CLI, `--cli-pin=claude-code` (or `codex`) for one. `AGENTD_CLI_AUTO_UPDATE`,
  `AGENTD_CLI_PIN` (`none` clears a flag pin) and `AGENTD_CLI_UPDATE_INTERVAL`
  override the flags when set;
  `--cli-update-interval` sets the interval (default `6h`, minimum `5m`). Pinned
  CLIs use the Dockerfile versions.
- `GET /api/v1/capabilities` adds `data.cli_updates`: auto-update and pinned
  state, interval, last and next check, last result and error, the image each
  provider uses, and per CLI the version in use, the release pin and the latest
  release. Each update, failure and prune is logged and appended to
  `{dataDir}/cli-updates.jsonl`; state is kept in `{dataDir}/cli-updates.json`.
- Cursor: AgentD has no Cursor provider, so there is nothing to update. The CLI
  registry lists it as unsupported, ready for a provider to be added.

## [2.6.2] - 2026-12-05

- Refresh the model catalog and keep it in one place. `pkg/modelcatalog` lists
  the default models with their effort levels, fast-mode support and reference
  prices; `GET /api/v1/capabilities` adds `data.models` (mirrored by the typed
  client), the dashboard builds its model, effort and fast controls from it, and
  cost estimates take current prices from it.
  Claude: `claude-opus-5`, `claude-sonnet-5`, `claude-fable-5`, `claude-opus-4-8`
  → `claude-opus-5-5` (default), `claude-fable-5-2`, `claude-sonnet-5-5`,
  `claude-haiku-5-5`; fast mode on Opus 5.5 (Opus 4.8 fast mode was removed by
  Anthropic on 2026-11-30).
  Codex (from `codex debug models`): `gpt-6-astra`, `gpt-6-sol` (default),
  `gpt-6-luna`, `gpt-5.6-sol`, `gpt-5.6-terra`, `gpt-5.6-luna`, `gpt-5.5` →
  `gpt-6.2-sol` (default), `gpt-6.2-astra`, `gpt-6.1-terra`, `gpt-6.1-sol`,
  `gpt-6-astra`, `gpt-6-sol`, `gpt-6-luna`, `gpt-5.6-luna`, all with fast mode.
  Exact IDs not in the list still pass through. Historical prices stay for past
  sessions; Claude Sonnet 5 is corrected to $2/$10 and `gpt-5.6-sol` to $5/$30.
- Authenticate Docker Claude on hosts without a Keychain (for example Linux)
  from a long-lived token: `{dataDir}/credentials/claude-oauth-token`, written by
  `claude setup-token`, daemon-owned and mode 0600. It is passed as
  `CLAUDE_CODE_OAUTH_TOKEN` only when no Claude credentials file resolves and the
  request sets no Claude auth. An unsafe or malformed file fails the launch.
  The token never enters the request manifest, session files, docker arguments
  or diagnostic logs; explicit-policy and restricted-local sessions never get it.
- Delete Docker's private env file as soon as `docker run` returns. It previously
  stayed in `$TMPDIR` after successful launches, holding granted secrets.
- Agent images: Claude Code 2.1.281 → 2.1.337, Codex 0.162.0 → 0.174.0, base
  `node:22-slim` → `node:26-slim`. `AGENTD_TAG_LATEST=0 docker/build.sh` builds
  versioned tags without moving `:latest`.

## [2.6.1] - 2026-11-03

- Keep cached snapshots readable during concurrent storage IO; publish replayed activity only after releasing storage operations.
- Reject short native stdin writes, retire input after any uncertain write, and prevent queued inputs from reusing a retired transport. Partial replacement input never authorizes a superseded turn boundary.
- Bound session activity reads to the session snapshot and cache incremental
  activity metadata per session, avoiding full provider-output replay on each GET.
  Queued polls and native input writes honor cancellation, including a provider
  that stops reading stdin; uncertain writes retire the input transport.
- Add exact `provider_permissions.allowed_tools` and `denied_tools` for restricted
  Docker Claude. Empty allowlists disable all built-in tools; deny wins. Tool
  inventory is separate from preapproval rules. Unsupported providers/profiles
  reject these grants with `execution_policy_unsupported`. Capabilities advertise
  `tool_policy_agents`; Codex arbitrary tool lists remain unsupported.

## [2.6.0] - 2026-10-30

- Add `provider_permissions.egress_allowlist` and `egress_diagnostics` for
  restricted Docker coding. A non-empty allowlist runs the session on a
  hash-scoped, default-deny proxy network that permits exactly the listed hosts
  plus the selected provider's API endpoints, which AgentD adds. Hosts follow
  the execution-policy exact-host rules; unrestricted mode, the local runtime
  and diagnostics without an allowlist are rejected. Absent or empty fields keep
  the existing behavior. Capabilities advertise
  `provider_permissions.egress_allowlist` and `egress_diagnostics`, plus additive
  `egress_policy.policy_fields` and `diagnostic_policy_fields`; the singular
  `policy_field` and `diagnostic_policy_field` strings are unchanged. The typed
  client mirrors these fields. Execution-policy provider endpoints now come from
  one shared table with no behavior change. Allowlists accept at most 64 hosts and
  reject local, alias and internal names (`localhost`, `host.docker.internal`,
  `host-gateway`, `*.local`, `*.internal`, `*.arpa`) and inet_aton shorthands.
  Session views report `provider_egress` with caller and effective hosts. Terminal
  container release also releases the session's policy proxy and network, and
  retains diagnostics; before this, provider-grant sessions leaked both.

## [2.5.0] - 2026-10-21

- Add qualified restricted local Claude on macOS in file-tools-only mode. Launch
  with `--restricted`, strict MCP isolation, private provider/home/temp paths and
  generated settings requiring approvals for file writes. Bash and web/agent
  tools remain disabled because no-model shell confinement is unproven. Async
  qualification verifies both approval modes through effective settings/rule
  readback, bypass refusal and no-turn bootstrap; failures remain unsupported.
  Capabilities add per-agent qualification/mode under
  `restricted_local_qualification.agents`, preserving the existing Codex fields.
  Keep `restricted_local_agents` limited to providers qualified with a confined
  shell; advertise file-only Claude under `restricted_local_file_tools_agents`.
  Local Claude requires explicit `provider_permissions.tools: "file_only"`;
  omitted or invalid opt-ins are refused. Either qualified list enables the
  local restricted runtime capability. A one-off model-backed canary on macOS
  (Claude Code 2.1.305, approval policy never) confirmed file tools refuse a
  symlink to an outside file, relative and absolute outside paths, the copied
  credential file, writes to /tmp and globbing above the work dir.
  Reject caller skills/trace for local Claude, refresh interrupted launch homes,
  and remove orphaned local homes at startup without removing conversations.
  Add a read-only helper for inspecting Claude launch arguments and settings.
  Docker restricted and unrestricted local provider behavior is unchanged.

## [2.4.0] - 2026-10-19

- Make agentctl a standalone AgentD client: remove orchestrator-specific
  references, configuration, routing, and plan supervision. Sessions tagged
  `managed_by: <name>` require their wrapper or `--force` for direct controls;
  reads stay available and policy refusals return usage exit 2. Add `mark` with
  required explicit `--as`, shared `--cursor-dir`, JSON output, and head-validated
  `--restore` so wrappers can preserve caller-aware waits around out-of-band
  controls.

- Restricted local Codex workers use a qualified read-confined permission profile
  with network disabled, private credential cleanup and durable approvals.
  No-model self-tests run in the background after listening and on executable
  changes. Startup/admissions do not wait; capabilities report pending,
  qualified or unqualified with the measured version/time. Shared temporary
  paths are denied and ancestor instructions remain readable. Unqualified
  providers/platforms (including Claude local) are refused.
- Shared permission changes also affect Docker: pending approvals expire after
  five minutes and send a decline; Codex permission-request declines use an
  explicit JSON-RPC error instead of an empty grant; MCP elicitation requests
  surface through approvals. Command and file-change approvals add a `warning`
  field describing execution outside the sandbox, on the host locally or in
  the container on Docker.
- `HTTP_PROXY`, `HTTPS_PROXY` and `ALL_PROXY` (case-insensitive) now require
  `secret_grants` on Docker too and are omitted from plaintext manifests.
  Restricted local mounts/volumes are rejected.

- Claude steering during tool execution no longer ends the replacement turn when the canceled tool reports `aborted_tools`; matching successful steer evidence is required, and permission denials remain failures.

- Restricted Codex Docker workers use a pinned default-deny seccomp profile
  for nested bubblewrap namespaces, without privileged containers or added
  capabilities. Caller security overrides remain rejected; other worker
  policies are unchanged.

- Restricted Codex coding workers retain local file and command tools inside
  their container workspace. Workspace-write sandboxing and approval policy
  stay enforced; separate web-only workers still have no local environment.

- Codex and combined Docker images now pin CLI 0.162.0 to match the qualified
  host version. Authentication and worker permissions are unchanged; existing
  containers retain their original CLI until replaced.

- Codex native errors retain nested messages and retry state. Failed or interrupted
  turns no longer become successful completion receipts.

- Claude native steering keeps the worker alive for its queued replacement
  instead of treating the interrupted turn as a terminal failure. Cancellation,
  deadlines and genuine provider failures keep their existing behavior.

- Claude native stream sessions now deliver permission prompts to the host
  approval console instead of silently denying explicit ask rules. Stored deny
  rules and restricted execution policy remain unchanged.

- Codex MCP tool-consent requests can receive an explicit human approval when
  their form has no input fields. Data and URL elicitation still cannot be
  accepted through the simple approval API; no consent is granted automatically.

- macOS Claude credential sync selects the signed-in user's exact keychain
  account, avoiding obsolete entries under the same service. Unanswered
  keychain reads time out after 15 seconds instead of stalling indefinitely.

- Claude one-shot sessions stop and report failure after a failed provider turn,
  even when the provider exits zero. Invalid cached OAuth credentials are rejected
  before worker launch, and logical session IDs map to valid Claude UUIDs.

- The dashboard Console now offers GPT-6 Astra, Sol, and Luna and defaults new
  Codex sessions to Sol, with Fast mode available for the new models. GPT-5.6
  models remain selectable manually.
- Fallback session cost estimates recognize the GPT-6 family using current
  Standard short-context reference prices and retain current GPT-5.6 prices for
  manual sessions; provider-reported costs still win.

## [2.3.3] — 2026-08-21

- Session **View** now opens in a non-modal right-side drawer. Clicking another
  active or historical row while the drawer is open replaces its metadata and
  readable conversation in place; stale fetches cannot overwrite the newest
  selection. Escape and the labeled close control dismiss the drawer.
- Active and History row actions now sit beneath the session ID and appear on
  row hover or keyboard focus, following the compact WordPress editor pattern.
  The redundant Actions columns were removed, while touch layouts keep the
  controls visible.
- The dashboard authentication gate now distinguishes a rejected bearer token
  from a daemon/network failure instead of claiming every capability-fetch
  error means the token is invalid.

## [2.3.2] — 2026-08-21

- Restricted Codex launches from the dashboard now omit the unrestricted
  `approval_mode` provider override. The request is governed exclusively by
  the validated execution policy instead of being correctly rejected as a
  potential policy widening.

## [2.3.1] — 2026-08-21

- Dashboard **View** now reconstructs a readable user/assistant transcript from
  durable session events while keeping the History table metadata-only. Active
  views continue streaming new conversation text without exposing raw event
  payloads in the transcript.
- Dashboard **Continue** now opens the selected session in the live Console,
  replays its full continuation lineage oldest-to-newest, and preserves those
  messages while warm prompts, steering, and cold follow-ups stream. Terminal
  receipts no longer replace the visible conversation with result-envelope
  JSON.

## [2.3.0] — 2026-08-21

- Native unrestricted Docker calls can declare a bounded maintained-container
  lease. Each completed provider turn becomes an idle warm boundary, a new
  idempotent `prompt` reuses the same provider transport without Docker startup,
  every turn retains its own timeout, and idle expiry commits the logical
  session's single immutable terminal receipt.
- Terminal Docker containers and launch materialization are removed
  immediately. A supervised background pass also removes only AgentD-labeled
  containers Docker proves have been stopped beyond the cleanup grace period;
  running/recent/unproven containers and retained provider volumes are never
  pruned by this pass.
- Added content-addressed portable provider-state archives and authenticated v1
  export, latest, download, upload, and cold-import endpoints. Archives contain
  a provenance manifest plus the provider conversation directory only—never
  credentials, host mounts, working-directory contents, or execution-policy
  authority. Imports require fresh mounts, work directory, and secret grants.
- Portable archives are bounded and validated before import. Unsafe tar paths,
  links/devices, cross-provider use, missing image provenance, active-turn
  snapshots, local runtime use, and restricted-policy import/export fail
  closed. Export/import helper containers have no network, no capabilities, and
  no attached credential or workspace mounts.
- The embedded live console exposes warm retention, idle expiry, automatic
  portable snapshots, explicit state export, next-prompt vs mid-turn steering,
  and full expandable native tool payloads. Active maintained sessions can be
  reopened from dashboard history without cold continuation.
- Capabilities and the Go client expose the maintained-container, cleanup, and
  portable-resume contracts. No durable database migration is required.

## [2.2.5] — 2026-08-21

- Runtime admission is supervised in the background. `/health` returns the
  latest timestamped snapshot immediately, marks stale evidence unavailable,
  and includes verified Docker daemon, image digest, version, commit, and
  provider stamp details without running Docker CLI calls on the request path.
  Passive runtimes refresh their ready timestamp on every monitor interval so
  they cannot become spuriously stale, and each runtime has an independent
  supervised loop so a slow Docker probe cannot delay another runtime.
- AgentD prewarms the shared Docker proxy at startup. Transient proxy startup
  failures are retryable without a daemon restart, successful state is
  revalidated against the configured image ID, the readiness allowance covers
  measured cold starts, and the invalid Squid `cache_dir null` initialization
  path is removed.
- Native v1 creation returns after durable admission while supervised runtime
  activation continues in the background. The existing WebSocket emits
  additive `session.progress` frames for admission, spawn, provider bootstrap,
  and running state; durable provider events retain their sequence contract.
- Unrestricted Docker Codex and Claude sessions retain only provider-native
  conversation state by default. Follow-ups resolve provider identity and root
  volume lineage from the durable store across daemon restarts, fail closed if
  the volume is missing, and send the exact Codex `thread/resume` request.
  First-generation sessions create their named volume before mounting it;
  only continuations require a previously retained volume to exist.
- Public sessions expose `provider_session_id`, `resumable`, and continuation
  lineage. The embedded dashboard can continue eligible Docker history and
  uses logical AgentD IDs instead of lossy provider-ID-only handoff.
- Release builds add stamped Codex-only and Claude-only runtime images and
  select them per provider, while retaining the combined compatibility image.
  Release installation and Docker verification require all provider images.
  Version/commit labels are applied after provider content layers so a
  stamp-only AgentD release reuses the exact tested CLI and sandbox contents.
- The macOS installer replaces an already-loaded launchd job with
  bootout/bootstrap/kickstart, preventing an upgraded binary and plist from
  leaving the previous in-memory daemon running. Bootstrap retries cover
  launchd's bounded asynchronous teardown window while persistent failure still
  aborts installation.

## [2.2.4] — 2026-08-20

- Codex's advertised provider endpoint set is now the exact pair
  `auth.openai.com` (ChatGPT OAuth refresh) and `chatgpt.com` (turn
  transport). `api.openai.com` remains separately advertised for
  `web_search`; callers choose the final exact allowlist, which remains
  hash-covered and is never widened by AgentD.
- Restricted Codex app-server launches force the provider-native
  `features.respect_system_proxy=true` setting in addition to AgentD's proxy
  environment. The agent image now provides system `bubblewrap`, eliminating
  the slow bundled fallback that previously exhausted native startup before
  the first provider byte.
- Restricted Docker admission performs a bounded proxy CONNECT preflight for
  every allowlisted host before provider launch. Dead policy proxies and
  unreachable endpoints fail with stable `egress_preflight_failed`; bounded
  native startup failures use `provider_startup_failed`.
- Added hash-covered, default-off `egress_diagnostics`. When selected, the
  private `0700`/`0600` session diagnostic area retains only CONNECT host names
  and timestamps under the existing redaction and retention lifecycle.
  Capabilities advertise the flag, default, and exact retained fields.
- Denied provider CONNECTs become `egress_denied` failures naming the host,
  including failures discovered after provider startup. Diagnostic read errors
  cannot replace the original typed cause.
- Added an opt-in real-Docker qualification that proves a complete minimal
  Codex turn, strict structured output, artifact, and terminal receipt under an
  exact-host policy, plus a missing-`auth.openai.com` negative case with a
  named typed failure instead of a session deadline.
- Public result, receipt, event, replay, and authentication contracts are
  unchanged.

## [2.2.3] — 2026-08-20

- Session diagnostic directories/files are now always tightened to
  owner-only `0700`/`0600`, including retained files and launchd service logs
  created by install/reinstall flows.
- Diagnostic mirrors redact exact prompts, prompt lines, secret-grant and
  credential-shaped environment values, nested JSON credential strings,
  encoded variants, and credential-shaped JSON/env fields. Oversize records
  are replaced with a redacted marker. Canonical events/replay remain exact.
- Added startup-configured `--diagnostic-logs` and
  `--diagnostic-log-retention` controls with higher-priority
  `AGENTD_DIAGNOSTIC_LOGS` and `AGENTD_DIAGNOSTIC_LOG_RETENTION` overrides.
  Defaults are enabled/seven days; retention `0` keeps indefinitely.
- Startup prunes only expired regular `.ndjson`/`.jsonl` diagnostic files,
  never follows symlinks, and the disable path creates no session log path.
- Added versioned `recovery` capability `1.0`. It explicitly advertises
  `daemon_restart: docker_only`, supported `docker`, and unsupported `local`
  only when durable Docker reconstruction is available; otherwise it reports
  recovery as unsupported. Existing replay and reconstruction fields remain
  unchanged for compatibility.

## [2.2.2] — 2026-08-20

- Replaced the stale, non-compiling unversioned concurrency test with an opt-in
  authenticated v1 process-boundary scenario using deterministic native
  provider fixtures and no paid model calls.
- The scenario now requires exactly 30 `completed` durable sessions and 30
  immutable `completed` receipts. Output or a closed socket cannot satisfy the
  gate.
- Each run preserves a redacted environment, exact per-session results,
  process-tree/RSS/virtual-memory/open-FD samples, latency percentiles, and
  daemon logs in private `0700` directories and `0600` files.

## [2.2.1] — 2026-08-20

- Added execution policy `2.1`, retaining policy `2.0` for compatibility.
  Policy `2.1` canonicalizes per-session memory, CPU, PID, and open-file
  ceilings into the effective policy hash. Callers may tighten, but not widen,
  AgentD's advertised defaults and maximums.
- Capabilities now advertise the resource policy field, defaults, minimums,
  maximums, and stable `resource_limit_exceeded` code. Invalid or widening
  limits fail with that typed error before admission.
- Restricted Docker sessions enforce the canonical values through memory/CPU
  cgroups, the PID cgroup controller, and soft/hard `RLIMIT_NOFILE`. Legacy
  `container.memory`/`container.cpus` values cannot bypass the execution policy.
- Docker OOM proof produces a typed `session.resource_limit_exceeded` event and
  failure result. The public result/event envelope and immutable terminal
  receipt schema are unchanged; receipts retain `state=failed, reason=failed`.
- Added opt-in real-Docker qualification for all four installed ceilings and a
  real 64 MiB OOM breach with typed terminal proof.

## [2.2.0] — 2026-08-20

AgentD 2.2 restores the public Docker canary with explicit policy-controlled
egress and truthful runtime readiness. The public API/event/result/receipt,
bearer/loopback, structured-output, and replay contracts are unchanged.

### Breaking policy changes

- Execution policy `2.0` replaces `1.0`. Every restricted request carries an
  `egress_allowlist` of canonical exact lowercase DNS hosts; it is returned in
  the effective policy and covered by `execution_policy_hash`. Empty denies all.
- Wildcards, suffix matches, schemes, ports, IP literals, duplicates, uppercase
  aliases, and endpoints outside AgentD's advertised provider/tool set fail
  admission. Codex advertises `chatgpt.com`; Claude advertises
  `api.anthropic.com`; canonical `web_search` advertises `api.openai.com`.

### Egress enforcement

- Replaced the shared static wildcard proxy policy with a private internal
  network and non-logging AgentD-managed Squid proxy for each session/effective
  policy. Only HTTPS CONNECT to the policy's exact hosts is allowed.
- Direct DNS/IP egress remains unroutable. Caller-supplied HTTP/HTTPS/ALL/NO
  proxy variables are rejected, and removing AgentD's proxy variables cannot
  create a direct route.
- Policy proxies disable Squid access/cache logs and Docker logging; generated
  policy directories/files use owner-only `0700`/`0600` modes and are removed
  with the owning ephemeral session.
- Capabilities now advertise the allowlist field, exact provider/tool hosts,
  default-deny behavior, mandatory proxy, and absence of direct/proxy-bypass
  authority.

### Readiness and clean execution

- Docker admission verifies daemon access plus both configured agent/proxy
  images before writing a durable session. Qualified builds also require exact
  OCI version and commit labels. Failure is typed `runtime_unavailable`.
- `/health` returns HTTP 503 with per-runtime readiness when an advertised
  runtime cannot admit work. The installer refuses missing or mismatched
  release-stamped images.
- A real-container qualification now proves restricted Codex starts no ambient
  `codex_apps` or MCP plugin process when plugins/MCP are disabled by policy.

### Release identity and migration

- Binary `--version`/`--build-info`, authenticated capabilities, Python wrapper
  metadata, Docker tags, and OCI image labels are built from and verified
  against the exact `v2.2.0` tag commit.
- Trading Floor must explicitly review the release diff, pin exact version and
  commit, request policy `2.0`, include the exact required egress hosts, and
  hash that full policy. No result, receipt, event, credential, or replay check
  may be relaxed during migration.

## [2.0.0] — 2026-08-10

AgentD 2.0 replaces the sidecar-era execution and byte-stream contracts with
provider-native Claude/Codex transport, durable logical sessions, replayable
typed events, reconstructable Docker generations, and external trace
observers. This is a deliberately breaking release.

### Breaking changes

- Removed the execution sidecar, its WebSocket/health port, and its normalized
  NDJSON protocol. Claude stream-json and Codex app-server JSON-RPC records are
  now the canonical provider transport.
- Removed unversioned session, log, and bidirectional WebSocket routes plus the
  corresponding legacy Go client methods. Consumers must use `/api/v1` and
  sequence-based replay; old byte offsets are not v1 cursors.
- Removed Grok and Cursor from the default runtime registry. AgentD 2.0
  qualifies native Claude and Codex execution only.
- Replaced in-memory duplicate-session behavior with durable idempotent create:
  the same key and request returns the same logical session; conflicting
  request content returns `idempotency_conflict`.
- New state defaults to the private `~/.agentd` data root. Pre-v1 NDJSON chat
  history remains read-only and is labeled `legacy_ndjson_unverified`.

### Durable sessions and streaming

- Added an append-only SQLite session, generation, event, control, and terminal
  receipt store with private filesystem permissions, integrity checks, and
  hashed backup/restore manifests.
- Added stable JSON event envelopes with schema version, event ID, logical
  sequence, generation, stream class, exact raw bytes, and raw SHA-256.
- Added commit-before-publish fanout, paginated replay from `after_sequence`,
  and a race-free stored-to-live WebSocket handshake with explicit gap and
  `indeterminate` reporting.
- Added durable prompt/steer, interrupt, cancel, administrative terminate,
  timeout, reconnect, and lost-generation resume controls with idempotency keys
  and requested/dispatched proof.
- Added immutable terminal receipts that distinguish completion, failure,
  cancellation, timeout, crash, termination, and indeterminate recovery.

### Docker reconstruction

- Docker sessions now run provider commands directly over attach/logs/wait and
  survive AgentD restarts without launching a duplicate provider process.
- Persisted and labeled job/session identity, request hash, generation,
  container ID, image reference and digest, and sandbox-profile version.
- Added startup reconciliation for running, exited, missing, duplicate, and
  crash-before-bind containers, including exact replay-prefix deduplication.
- Added controlled shutdown that closes admission, drains local work, and
  preserves reconstructable Docker generations.

### Clients and observers

- Migrated `agentd attach`, `agentd dispatch`, the TUI, embedded dashboard,
  named chats, chat history, and the Go client to the durable v1 API.
- Added a version/capability handshake for AgentD, API, event schema, native
  providers, runtimes, replay, reconstruction, lifecycle controls, and plugins.
- Added an allowlisted external observer protocol with clean environments,
  compatibility handshake, replay-safe acknowledgements, durable checkpoints,
  health/lag reporting, and caller-selected `best_effort` or `required` policy.
- Qualified the independently maintained OpenTraces adapter end to end. Trace
  capture is local-only unless a separate remote is explicitly configured.

### Migration

- Update callers to `/api/v1`, persist the last contiguous event sequence, and
  reconnect with `after_sequence` before following the live stream.
- Treat create keys as durable job identities and reuse them only with the
  exact same request.
- Configure optional observers in `~/.agentd/plugins.json`; observer failure
  never gains lifecycle authority over a session.

## [0.9.0] — 2026-07-21

Harness refresh: adapters re-verified against the July 2026 CLI surfaces,
two new agents, and clean-context sessions as a first-class feature. All
isolation claims below were verified by probing the model (asking it to
enumerate its own context), not by config inspection.

### Features
- **Clean-context sessions** (`context: "clean"` on `SessionRequest`): each
  adapter isolates by its verified route. codex, grok, and cursor materialize
  a minimal ephemeral home (only the CLI's own auth + minimal config;
  keychain symlink where required) and tear it down on close. claude keeps
  its real HOME — an ephemeral home breaks subscription OAuth — and isolates
  via `--safe-mode` plus the flag set below, the combination that probed
  clean. All clean sessions also run under a strict env allowlist (no
  `XDG_*`, `NODE_OPTIONS`/`NODE_PATH`, or host `CODEX_HOME`). Auto-discovery
  is forced off. Residual leakage that cannot be stripped is reported in a
  new `contamination` field on `SessionInfo`, in the sidecar `/health`
  response, and as a `system{subtype:"contamination"}` event in the NDJSON
  stream. Not supported on the legacy `local-pipe` runtime; on `docker`,
  clean context covers claude and codex only (the agent image bundles
  neither grok nor cursor).
- **grok agent** (native xAI CLI, single-turn prompt mode): streaming-json
  normalization (thought/text deltas, terminal result with usage + cost),
  fake-HOME clean context. Known limit: grok 0.2.106 emits no tool events.
- **cursor agent** (cursor-agent CLI, prompt mode): stream-json normalization
  including tool_use/tool_result mapping; clean context via fake HOME +
  keychain symlink. Known limit: account-level user rules sync server-side
  and cannot be stripped — always reported as contamination.
- **Effort/service-tier options**: `effort` on `SessionRequest` (claude
  `--effort`, codex `model_reasoning_effort`, grok `--reasoning-effort`),
  `service_tier` on `CodexConfig`, `system_prompt` on `ClaudeConfig`.
- **Claude effort pairing**: `--effort xhigh|max` automatically pairs with
  `alwaysThinkingEnabled: true` settings (xhigh returns an API 400 without it).
- **Isolation self-tests**: `pkg/e2e` clean-context probes per adapter launch
  the real CLI through the sidecar against the real host HOME and assert the
  model reports an empty context (accepted residuals excepted).

### Fixes & hardening
- **Claude clean context uses `--safe-mode`**: the 2026-03 isolation flag set
  (settings override + strict empty MCP config) no longer strips plugin MCP
  servers, skills, or host CLAUDE.md on claude 2.1.216 (re-probed). The old
  set is retained as defense-in-depth. Subscription OAuth survives safe-mode.
- **Claude `--bare` guarded**: fails fast unless `ANTHROPIC_API_KEY` is
  available — bare mode does not load OAuth/keychain credentials.
- **Codex exec stdin**: exec-mode spawns no longer create a stdin pipe; the
  process reads `/dev/null` unconditionally (a detached codex with open
  stdin blocks forever).
- **Codex clean home**: ephemeral `CODEX_HOME` per session with only
  `auth.json` + minimal `config.toml`; removed on close.

### Known contamination residuals (probe-verified)
- claude: CLI-bundled skills under `--safe-mode`
- codex: built-in skills new in 0.144 (imagegen, skill-creator, …)
- grok: 4 built-in CLI skills
- cursor: server-side account rules (unstrippable)

### Deferred
- **agy (jetski)**: no adapter. Headless permission auto-deny and the
  fake-HOME onboarding wizard are both solved, but print mode never binds
  the working directory (writes land in the CLI's internal scratch dir).
  Full failure matrix in `docs/agy-jetski-notes.md`.

## [0.8.0] — 2026-03-25

### Features
- **Container lifecycle hooks**: New `lifecycle` field on `SessionRequest` with four hook points —
  `pre_init` (before agent start), `post_init` (after agent init), `sidecar` (background process),
  and `post_run` (after agent exit). Hooks execute inside the sidecar process, emit output as
  `system` events in the NDJSON stream, and support configurable timeouts. Pre-init and post-init
  failures are fatal (session fails with exit code 1). Works on both local and Docker runtimes.
- **Volumes convenience field**: New `volumes` string array on `SessionRequest` accepts Docker's
  `host:container[:mode]` syntax. Parsed into `Mount` structs and merged with existing `mounts`
  field. Simplifies bind-mount configuration for orchestrators.
- **Hook environment variables**: All hooks receive `SESSION_ID`, `TASK_ID`, `AGENT`, and
  `WORK_DIR`. Post-init and sidecar hooks also receive `AGENT_PID`.
- **Sidecar hook process management**: Background sidecar hooks receive SIGTERM when the agent
  exits, with a 5-second grace period before SIGKILL.
- **Session identity env vars**: `SESSION_ID` and `TASK_ID` are now passed to both Docker and
  local sidecar runtimes for use by hooks and agent configuration.

### Documentation
- New guide: [Container Lifecycle Hooks](docs/guides/lifecycle-hooks.md) — full reference with
  lifecycle sequence, environment variables, use cases (workspace setup, cost watchdog, artifact
  extraction, security sandbox), and error handling.

## [0.7.0] — 2026-03-22

### Features
- **Team spawning support**: New `TeamConfig` on `SessionRequest` enables Claude Code's Agent
  Teams inbox protocol. When set, agentruntime passes `--agent-id`, `--agent-name`, `--team-name`
  flags and sets `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=1` on the Claude process. Orchestrators
  scaffold team directories; agentruntime validates and spawns.
- **Docker team directory mount**: Team sessions on Docker automatically bind-mount
  `~/.claude/teams/{name}/` into the container so the Claude binary can read/write inbox files.
- **Session team metadata**: `SessionInfo` and `SessionSummary` expose team name and agent name.
  Sessions are auto-tagged with `team:{name}` and `team_agent:{agent_name}` for filtering.
- **Bare mode**: New `bare` field on `ClaudeConfig` passes `--bare` flag to Claude Code
  (skip hooks, plugins, LSP, automem, CLAUDE.md — clean room mode).
- **Validation**: Team sessions require `agent_name`, validate team directory exists on disk,
  and auto-generate `agent_id` in `name@team` format if not provided.

## [0.6.5] — 2026-03-20

### Bug Fixes
- **Chat resume not wired** (#8): `lookupResumeSessionID` dropped pre-resolved Claude session
  IDs from the chat manager because no agentruntime session matched and the Docker volume
  filesystem scan returned empty. Now passes the raw ID through as a fallback — the chat
  manager already resolved it to the correct Claude session ID.

## [0.6.4] — 2026-03-20

### Bug Fixes
- **Docker batch chats stuck "running" permanently** (#7): `watchSessionLoop` only transitioned
  chats to idle on process exit, but chat sessions spawn interactive (process never exits between
  turns). Now transitions to idle on result events (turn completion). The old interactive session
  is killed after transitioning. The ticker remains as a safety net for crashes.

## [0.6.3] — 2026-03-20

### Bug Fixes
- **Chat stuck "running" after session exit** (#7): Three recovery gaps in the chat manager —
  `respawnAfterMissing` now starts a session watcher on the new session (was missing, leaving
  chats permanently stuck); `watchSessionLoop` detects nil handles on running sessions and
  treats them as exits; `injectStdin` failures now trigger a respawn instead of a 500 error.
- **PendingMessage 30–45s clearing delay** (#6): Root cause was the same missing watcher —
  result signals from the respawned session were never consumed, so PendingMessage only cleared
  when the session fully exited. Now clears within one poll cycle (~2s).

## [0.6.2] — 2026-03-20

### Bug Fixes
- **Result channel race condition** (#6): Replaced single-fire `NotifyResult` channel with
  close-and-replace pattern. Each `NotifyResult()` call closes the current channel (waking all
  watchers) and creates a fresh one for the next turn. `watchSessionLoop` re-fetches
  `ResultCh()` each iteration to track the latest channel.

## [0.6.1] — 2026-03-20

### Bug Fixes
- **PendingMessage not clearing on result event**: Added `NotifyResult` / `ResultCh` mechanism
  on sessions. `parseAndTrackEvent` fires `NotifyResult()` on result events. `watchSessionLoop`
  selects on `ResultCh()` to clear PendingMessage mid-session without waiting for full exit.
- **Docker resume_session**: Session tags now carry `claude_session_id` for cross-respawn resume.
  `handleSessionExit` captures it from the exiting session's tags.

## [0.6.0] — 2026-03-20

### Terminal UI (agentd-tui)
- **Bubble Tea TUI client**: `agentd-tui` — full terminal client with glamour markdown rendering, debounced re-renders, and scroll-follow mode.
- **Session history**: Loads prior chat history from the logs API on connect.
- **Auto-reconnect**: Reconnects to dead sessions automatically on next message.
- **--create flag**: Creates a new chat session if none exists.
- **Session context**: TUI sessions resume with prior Claude session ID for continuity.
- **Event filtering**: Suppresses result/exit noise; shows `You:` prefix on user turns.
- Marked experimental; known gaps documented.

### Named Persistent Chats
- **Chat API**: Full REST API for named chat sessions — create, attach, delete, config PATCH.
- **CLI commands**: `agentd chat` subcommands including `attach` for interactive TUI.
- **Daemon wiring**: Chat registry and manager integrated into agentd lifecycle (Phases 1–7).
- **Session respawn**: Automatic respawn on disconnect; WatchSession starts on initial spawn.
- **Config deep-merge**: PATCH config deep-merges rather than replacing.
- **Claude resume**: Session ID wired across chat respawns for conversation continuity.

### Dashboard Embedded
- **go:embed**: Dashboard assets embedded directly into the agentd binary — no external file dependency.
- **Session history tab**: Log-based backend serving session history in the dashboard.
- **Active tab fix**: Filters out completed/failed sessions from the Active view.

### Cost Estimation
- **Token-based cost**: Cost estimation from token counts on result events.
- **cost_usd capture**: `cost_usd` captured from Claude's native event output when present.

### Config Auto-Discovery
- **Claude Code & Codex cascade**: Full replication of Claude Code and Codex CLI config discovery rules — project root walk, home dir, XDG, env overrides.

### Install & Service Management
- **Install scripts**: `install.sh` / `uninstall.sh` with launchd (macOS) and systemd (Linux) service wiring.
- **PATH setup**: Expands `~` in launchd plist, adds `~/.local/bin` to PATH.
- **Reinstall**: `rm` before `cp` to avoid macOS cached-binary kills; includes agentd-tui.

### Interactive Session Fixes
- **Stdin routing**: Route stdin through `SendPrompt` for interactive sidecar sessions.
- **Result grace disabled**: Interactive sessions no longer hit the result grace-period kill.
- **PendingMessage guard**: Marks pending on stdin injection to prevent concurrent floods.
- **NDJSON in stdout**: Handle raw NDJSON in stdout frames, not just base64.

### Bug Fixes
- **AGENT_PROMPT newlines** (Docker): Base64-encode prompt in env var; sidecar decodes. Fixes Docker rejecting prompts containing newlines.
- **Replay coalescing**: Coalesce replay deltas instead of skipping; filter heartbeat/hook noise.
- **Delta skip during replay**: Skip delta chunks during replay and suppress duplicate result events.
- **Arrow keys / mouse scroll**: TUI viewport now accepts arrow keys and mouse scroll.
- **Codex bubblewrap**: Disable Codex bubblewrap sandbox inside Docker containers.
- **Data race in attach tests**: Pass stdin explicitly instead of swapping global.
- **PyPI workflow**: `skip-existing` to handle retagged releases.

## [0.5.0] — 2026-03-19

### Stall Detection
- **Two-phase stall detection**: Advisory warning at 10 min of silence, hard kill at 50 min. Result marker early exit: force-kill after 10s grace when agent emits result but process doesn't exit (fixes hung MCP servers).
- **Configurable**: `stall_warning_timeout`, `stall_kill_timeout`, `result_grace_period` via `AGENT_CONFIG`. Set `-1` to disable individual phases.

### Session Persistence
- **Named Docker volumes**: `agentruntime-vol-{sessionID}` mounted at `~/.claude/projects/` for session continuity across container restarts. Enables `--resume` across container lifecycles.
- **API**: `persist_session: true` on SessionRequest. Volume reuse for resumed sessions. `DELETE /sessions/:id?remove_volume=true` for explicit cleanup.

### WebSocket Log Forwarding
- **NDJSON log catch-up**: When replay buffer wraps on long sessions, bridge falls back to disk-based NDJSON log file. `gap` flag on replay frames signals missing data.
- **Daemon restart recovery**: Recovered sessions restore from NDJSON log files.

### Dashboard
- **Ops dashboard** at `/dashboard/`: dark theme, auto-refreshing sessions table, click-to-detail with live WS event log, session metrics (tokens, tools, cost, uptime).
- **Branding**: SVG wordmark, GitHub/issues links, footer with report-issue link.
- **Vanilla JS**: No build tools, three files (HTML, JS, CSS).

### Rich System Events
- **Heartbeat**: Every 10s with uptime, tokens, tool calls, agent status. Flows through replay buffer.
- **Tool call tracking**: New counter in event metrics.

### Error Handling
- **Codex JSONL false-positive prevention**: `ClassifyFromEvents()` filters to `agent_message` and `error` types only, ignoring embedded MCP results.
- **Fatal error fast-fail**: Sidecar detects repeated auth errors from stderr, emits `fatal: true` error event, kills agent immediately. Consumers stop waiting.
- **New patterns**: `refresh_token_reused`, `Failed to refresh token`, `API usage limits`.

### Multi-Runtime
- **Both runtimes active simultaneously**: `--runtime` sets default, both `local` and `docker` always available. Callers select per-session via `runtime` field.
- **Recovery on all runtimes**: Not just primary.
- **Cleanup on all runtimes**: `errors.Join()` aggregation at shutdown.

### Codex Token Refresh
- **Proactive refresh**: JWT expiry checking with 24h threshold. Automatic refresh via OpenAI's Auth0 endpoint. 12h check interval. Atomic file writes.
- **Graceful degradation**: Logs actionable "run codex login" message on failure.

### Security
- **API key stripping**: Local runtime strips `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` from sidecar env so agents use OAuth.
- **Host state isolation**: Removed blind copy of `~/.claude.json` into session dirs.
- **Mount pre-creation**: Single-file bind-mount sources auto-created to prevent Docker directory creation.
- **Materializer guard**: Auto-infers claude/codex config block from agent name.
- **AGENT_PROMPT**: Docker runtime passes prompt via env for fire-and-forget mode so Claude exits after result.
- **Session ID passthrough**: Callers can set `session_id` on requests (valid UUID, rejects duplicates).

### Documentation
- Six configuration guides (Claude, Codex, MCP, env vars, hooks, skills/agents/plugins)
- Credential architecture guide
- Research-backed specs for all features
- Auto-discovery spec (773 lines) with exact Claude Code and Codex CLI cascade rules

## [0.4.0] — 2026-03-18

### Security
- **Error classification**: 12 regex patterns classify agent errors (model_not_found, auth_error, rate_limit, etc.) with `error_category` and `retryable` on exit events.
- **Project root validation**: Reject sensitive dirs, path traversal, filesystem root.
- **iptables isolation**: Linux inter-container lateral movement blocked.
- **Startup crash detection**: Zero tokens + minimal output heuristic.
- **Timestamp fix**: WS events now always carry timestamps.

### Session Improvements
- **Runtime metrics API**: last_activity, tokens, cost, tool calls, uptime on `/sessions/:id/info`.
- **`--effort` flag** for Claude agent.
- **NO_PROXY `host-gateway`** for Linux Docker.

## [0.3.0] — 2026-03-17

### Plumbing Gap Audit & Fixes
- **AGENT_CONFIG envelope**: Sidecar now reads `AGENT_CONFIG` env var for model, resume_session, env, max_turns, allowed_tools, approval_mode. Full config passthrough from daemon to agent CLI.
- **Bridge protocol upgrade**: Daemon bridge now supports `steer`, `interrupt`, `context`, `mention` command types in addition to `stdin`. All five sidecar commands are reachable from clients.
- **Session lifecycle**: `handleDeleteSession` now calls `Remove()` — sessions no longer accumulate in memory forever. Added `ShutdownAll()` for graceful daemon shutdown. Configurable `--max-sessions` limit.
- **Credential auto-discovery**: Materializer automatically finds Claude credentials from sync cache (`{dataDir}/credentials/`) or host (`~/.claude/.credentials.json`). Same for Codex (`~/.codex/auth.json`).
- **Dead code removed**: OpenCodeAgent, OpenSandboxRuntime, unsupportedBackend all removed. `mustRawMessage` panic replaced with error return.
- **Docker proxy lifecycle**: `NetworkManager.Cleanup()` called on graceful shutdown. Proxy container stopped when daemon exits.
- **Log extension fix**: Info endpoint now returns correct `.ndjson` extension.
- **Exit error_detail**: `ExitResult` now carries `ErrorDetail` string from sidecar exit frames.

### Dashboard
- **v3 rewrite**: Spawn-on-demand with dropdown count selectors (1/5/10/15/20/30)
- **Event stream modal**: Click any session card to see live NDJSON event stream with type filters (user_message, agent_message, tool_use, tool_result, result, progress, error, system)
- **User messages in stream**: Initial prompt and steers appear as teal `user_message` entries
- **System init expanded**: First system event shows model, tools count, MCP servers, agents, permissions mode
- **TTFT benchmark**: One-click benchmark with dropdown for Claude default/Haiku/Sonnet, Codex, All Combinations
- **Session actions**: Steer (interactive), retry (kill + respawn), resume (new session inheriting old context), kill per session
- **Kill-all split**: Dropdown with Kill All Claude / Kill All Codex
- **Config panel**: Custom prompt, env vars, CLAUDE.md, MCP servers, container settings
- **Performance timing**: boot_ms, ttft_ms, duration_ms per session with averages in stats bar
- **localStorage persistence**: Session IDs survive page refresh, auto-recovered from agentd on reload
- **Benchmark tracking**: Benchmark sessions tracked in dashboard state, properly cleaned up

### Testing
- 498 tests (up from 381), 25 fuzz targets, 100+ adversarial tests
- New test suites: bridge steerable commands, AGENT_CONFIG adversarial, session lifecycle adversarial, credential auto-discovery, concurrent use cases, fuzz targets for new surfaces
- Compile-time interface assertions for all key types

## [0.2.1] — 2026-03-16 (evening)

### Session Preservation
- Per-session Claude/Codex home directories under daemon data dir
- Claude session discovery via `sessions/*.json` mtime-based lookup
- Codex session discovery via local history
- `resume_session` field wired through to `--resume --session-id` flags
- Credential sync from macOS Keychain (`--credential-sync` daemon flag)
- Session info endpoint (`GET /sessions/:id/info`) with host paths and URLs

### Docker Hardening
- Orphan container recovery on daemon restart via Docker labels
- NDJSON log replay from recovered sessions
- Container mount path fix (`/root/` → `/home/agent/`)
- `.claude.json` trust bypass (onboarding, workspace trust, dangerous mode skip)
- Docker env-file lifecycle fix (cleanup after container reads, not before)

### Bug Fixes
- Fix replay buffer data race in bridge readPump
- Fix session ID path traversal in temp dir names (dots in sanitization)
- Fix local runtime empty env (nil vs empty slice)
- Fix Docker env-file leaking parent env
- Fix import cycle materializer→api→runtime→materializer

## [0.2.0] — 2026-03-16 (afternoon)

### Sidecar v2 Architecture
- `cmd/sidecar/` — Go binary that runs inside Docker containers
- Claude dual-channel backend: JSONL stdio (`--output-format stream-json --input-format stream-json`) + embedded MCP IDE bridge
- Codex app-server backend: JSON-RPC via `codex app-server --listen stdio://` + `codex exec --json` for prompt mode
- Normalized event schema: `agent_message`, `tool_use`, `tool_result`, `result`, `progress`, `system`, `error`, `exit`
- Streaming deltas via `--include-partial-messages`
- Context injection via `context` and `mention` sidecar commands
- Generic command backend for arbitrary agents
- `wsHandle` — WS-backed ProcessHandle shared by local and Docker runtimes

### Docker Runtime
- Detached container mode (`-d`) with port mapping (`-p 0:9090`)
- Managed `agentruntime-agents` bridge network
- Squid proxy sidecar (`agentruntime-proxy`) for egress control
- Config materialization into per-session container homes
- Security hardening: `--init`, `--cap-drop ALL`, `--cap-add DAC_OVERRIDE`, `no-new-privileges`
- Health check loop with sidecar `/health` endpoint
- Multi-stage Dockerfile with Go sidecar build

### Local Sidecar Runtime
- Local runtime uses same sidecar v2 protocol as Docker
- Host process sidecar with free port allocation and WS dial
- Same normalized events whether local or Docker

### Network Manager
- `sync.Once` for concurrent proxy setup (race fix)
- `--type container` for Docker inspect disambiguation
- "Already exists" treated as success for idempotent network creation

## [0.1.0] — 2026-03-16 (morning)

### Core Architecture
- Runtime interface (`Spawn`, `Recover`, `Name`)
- Agent interface (`BuildCmd`, `Name`, `ParseOutput`)
- ProcessHandle abstraction (StdIO, lifecycle, recovery metadata)
- Session manager with replay buffer (1 MiB, condition-variable based)
- Persistent NDJSON session logs mirrored from replay buffer

### HTTP API
- `POST /sessions` — create session from `SessionRequest`
- `GET /sessions` — list sessions
- `GET /sessions/:id` — raw session snapshot
- `DELETE /sessions/:id` — kill session
- `GET /sessions/:id/logs?cursor=N` — incremental log polling
- `GET /sessions/:id/log` — full log download
- `GET /ws/sessions/:id` — daemon WebSocket bridge

### Agents
- Claude Code: prompt mode (`-p`) and interactive mode
- Codex: prompt mode (`exec --json`) and interactive mode (`app-server`)
- Structured output parsing for both agents

### SessionRequest Schema
- Agent, prompt, work_dir, mounts, env, timeout, interactive, PTY
- `claude` config block: settings_json, claude_md, mcp_json, credentials_path
- `codex` config block: config_toml, instructions, approval_mode
- `mcp_servers` array with `${HOST_GATEWAY}` resolution
- `container` config: image, memory, cpus, network, security_opt

### Go Client SDK
- HTTP client for session CRUD + log streaming
- `agentd dispatch --config` CLI for YAML-based dispatch

### Testing Foundation
- Replay buffer, local runtime, bridge, agent parsing tests
- Adversarial tests for API, materializer, client, Docker runtime
- Fuzz targets for API, client, bridge, materializer, session, agents
- E2E subprocess daemon tests

---

## Dashboard Changelog

### [dashboard 0.3.0] — 2026-03-17

- **Spawn-on-demand**: Empty grid with spawn buttons, agents created on click
- **Dropdown counts**: 1/5/10/15/20/30 per agent/mode combination
- **Event stream modal**: Live NDJSON viewer with type filters, auto-scroll
- **User messages**: Initial prompt + steers visible in event stream (teal italic)
- **System init**: Model, tools, MCP servers, permissions expanded on first event
- **TTFT benchmark**: One-click with model dropdown, streaming results
- **Session actions**: Steer, retry, resume, kill per card
- **Config injection**: Custom prompt, env vars, CLAUDE.md, MCP servers, container settings
- **Performance timing**: boot_ms, ttft_ms, duration_ms per session
- **Kill-all split**: By agent type (Claude/Codex)
- **localStorage**: Session IDs persist across page refresh
- **Benchmark tracking**: Benchmark sessions properly tracked and cleaned up

### [dashboard 0.2.0] — 2026-03-17

- Initial concurrency dashboard — 30-session WS monitor with steering
- Session cards with blinking status dots, token counts, last text preview
- Steer button for interactive sessions
- Kill individual + kill all

### [dashboard 0.1.0] — 2026-03-17

- Auto-spawn N sessions at startup (replaced by spawn-on-demand in 0.2.0)
