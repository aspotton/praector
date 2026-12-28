# Operating Praector

[Documentation index](README.md) · [Roadmap](../ROADMAP.md) · [CLI](CLI.md) · [Workspaces](WORKSPACES.md) · [State and recovery](STATE_AND_RECOVERY.md)

This is the practical operator guide for installing, initializing, running, observing, accepting, and troubleshooting Praector.

## Requirements

Runtime:

- Linux or macOS (runtime-tested); Windows binaries are cross-built, with full Windows runtime validation/support tracked in the near-term roadmap
- Git
- Dolt 2.x
- OpenCode
- GitHub CLI (`gh`) when using pull-request delivery

The native executable has no Python runtime dependency. File locking and process-tree cleanup use OS-specific adapters; one scheduler/daemon still owns execution for a given `PRAECTOR_HOME`.

Release archives bundle a pinned Dolt executable as a `bin/dolt` sidecar, so a
user who installs from a release archive does not need a separate system-wide
Dolt install. A `go build` / `go run` build and the `windows-arm64` archive
(which has no upstream Dolt asset yet) still resolve Dolt from `PATH`. Dolt is
located by one resolver in precedence order — the `PRAECTOR_DOLT` override, then
the bundled `$PRAECTOR_HOME/bin/dolt` (and a `bin/dolt` next to the running
executable), then `PATH` — and `praector doctor` reports the resolved path, its
source (`override` / `bundled` / `PATH`), and its version.

## Install

Build the host executable from source with Go:

```bash
make build
```

On Linux/macOS, install to the user path with:

```bash
make install
```

Or copy `dist/praector` / `dist/praector.exe` to any directory on `PATH`. To produce the full release matrix manually:

```bash
make build-all
```

A source build resolves Dolt from `PATH` — install a Dolt 2.x binary and keep it
on `PATH` (or point `PRAECTOR_DOLT` at it). Installing from a prebuilt release
archive instead ships a bundled `bin/dolt` sidecar; see
[Downloading a release](../README.md#downloading-a-release) for the canonical install that
places Dolt in `$PRAECTOR_HOME/bin` so it resolves without `PATH`.

Validate:

```bash
praector --version
praector doctor
```

Normal Praector operation uses the native executable.

## Praector home

Default:

```text
~/.praector
```

Contains:

```text
state/           Dolt repository
logs/            attempt logs
worktrees/       Collection/task worktrees
bin/dolt         bundled Dolt sidecar when installed from a release archive (optional)
state.lock       Dolt mutation lock
scheduler.lock   exclusive scheduler ownership lock
```

Override:

```bash
export PRAECTOR_HOME=/srv/praector-dev
```

Use a separate `PRAECTOR_HOME` when you want isolated test state without touching another Praector environment.

## Initialize a Project

Run inside an existing Git repository:

```bash
cd ~/src/my-project
praector init --opencode /path/to/opencode
```

Optional:

```bash
praector init \
  --name my-project \
  --base-branch main \
  --opencode /path/to/opencode
```

This creates:

```text
.praector/project.toml
```

and registers the Project in Dolt.

## Project configuration

Example marker:

```toml
version = 1

[project]
id = "PRJ-..."
name = "my-project"

[workspace]
type = "git"
repository = ".."
base_branch = "main"

[harness]
default = "opencode"
command = "/path/to/opencode"

[models]
explore = ""
coordinator = ""
critic = ""
plan_review = ""
research = ""
implement = ""
review = ""
advise = ""
challenge = ""
verify = ""

[verification]
level = "auto"

[limits]
max_task_depth = 8
max_tasks_per_collection = 100
max_children_per_task = 10
max_parallel_tasks = 4
max_attempts_per_task = 3
task_timeout_seconds = 3600
```

Empty model values mean "use OpenCode's normal/default model".

Example profile-specific models:

```toml
[models]
coordinator = "local/qwen-reasoning"
critic = "local/qwen-reasoning"
plan_review = "local/qwen-reasoning"
research = "local/qwen-fast"
implement = "local/qwen-code"
review = "local/qwen-reasoning"
advise = "local/qwen-reasoning"
challenge = "local/qwen-reasoning"
verify = "local/qwen-reasoning"
```

Project commands sync marker configuration into durable Project state.

A `[capabilities]` block may also set `current_external_research`, `browser`, and
`base_fetch` (all optional; defaults are shown in the capabilities section below). `base_fetch`
(default `true`) gates the once-per-Collection origin base refresh described in
**Base freshness (origin fetch at Collection start)** below, with a `PRAECTOR_BASE_FETCH`
environment override that wins over the file.

### Verification on new submissions

The scheduler freezes `[verification]` when the Collection starts. Choose `auto` (default), `basic`, `standard`, `strict` or `critical`. The [policy and runner guide](VERIFICATION.md) explains risk escalation, exact selectors, the optional project adapter and the trust boundary. Confirm the daemon can run the project's toolchain in a clean checkout. Existing Collections keep their original behavior.

## Preflight

Before creating a Collection, `praector run` verifies:

- Git executable;
- Dolt executable;
- Praector CLI executable (workers call it for durable delegation/results);
- configured OpenCode executable;
- repository existence and Git validity.

Run manually:

```bash
praector doctor
```

## Run a Collection

Attached:

```bash
praector run "Add a small JSON endpoint, tests, and documentation"
```

The command remains attached until the Collection becomes `COMPLETE` or `BLOCKED`.

Detached:

```bash
praector run --detach "Add enterprise SSO"
praector daemon
```

Override worker count for the invocation:

```bash
praector run --max-workers 2 "..."
praector daemon --max-workers 2
```

## MCP server (optional, local)

When enabled, a running `praector daemon` also hosts a **loopback-only**
(127.0.0.1) streamable-HTTP MCP listener as a background goroutine, so AI agents
speaking MCP can drive the same durable control plane the CLI uses. It is
**disabled by default** and **binds loopback only**. Transport authentication is a
shared static **bearer token** (`[mcp] token` / `PRAECTOR_MCP_TOKEN`): when one is
configured, every MCP request — tool calls, `tools/list`, resources, and the SSE
`GET` alike — must present `Authorization: Bearer <token>`, verified with a
constant-time compare and rejected with HTTP 401 (plus a `WWW-Authenticate: Bearer`
challenge) before any dispatch. This is **transport authentication only**: the token
proves the caller holds the shared secret and grants **no** bypass of the
review/acceptance/privileged gates; it is **not** MCP OAuth 2.1 conformance (no
authorization server, PKCE, dynamic registration, or Protected Resource Metadata) and
is **not** authorization. When no token is set, loopback binds run exactly as before
(no authentication added). Serving a non-loopback address remains a **separate,
explicit, default-off** `allow_external` opt-in (below) — an intentional deviation from
the MCP specification's bind-to-loopback SHOULD — but a non-loopback bind now
**requires a token**: a tokenless non-loopback bind refuses to start at bind time. With
a token set, `allow_external` prints a loud startup warning and relaxes **only** the
Host/Origin authority gate to a DNS-rebinding/CSRF-shaped Origin check on top of the
token gate, never access control.

Enable it in `~/.praector/config.toml`:

```toml
[mcp]
enabled = true
addr = "127.0.0.1:8765"        # optional; loopback only by default
privileged = false             # optional; expose privileged write tools (init/registration, pr/accept/cleanup) when the listener is already enabled
allow_external = false         # optional; allow a NON-loopback bind addr under the reduced CSRF-shaped Origin check (default off; requires a token, see below)
token = ""                     # optional; shared static bearer token gating every request (transport auth only, never authorization); a non-empty value also REQUIRES an explicit non-loopback bind to set one
```

`enabled` is the only setting that starts the listener; `privileged`,
`allow_external`, and `token` never enable MCP by themselves — they widen the exposed
tool surface, the bind/authority posture, and the request-authentication posture on an
already-enabled listener, respectively.

or for a single invocation via the `PRAECTOR_MCP` environment override (a truthy
token toggles enablement; any other value is treated as an explicit loopback
`host:port`):

```bash
PRAECTOR_MCP=1 praector daemon
PRAECTOR_MCP=127.0.0.1:9000 praector daemon
PRAECTOR_MCP_PRIVILEGED=1 praector daemon   # on an already-enabled listener, also expose the privileged write tools (this alone does NOT start the listener)
PRAECTOR_MCP_ALLOW_EXTERNAL=1 praector daemon   # on an already-enabled listener, permit a non-loopback addr; never auto-enabled from PRAECTOR_MCP alone; a non-loopback bind additionally requires PRAECTOR_MCP_TOKEN
PRAECTOR_MCP_TOKEN=<shared-secret> praector daemon   # gate every request with this bearer token; when set it wins over the [mcp] token from the file (an empty value leaves the file token untouched); the value is never logged
```

The listener is decoupled from the reconcile loop and the scheduler lock. It
performs only durable Store reads and enqueue-only actions (for example
`praector_run` and `praector_task_request` create durable work that the running
daemon then executes); it never launches worker processes or runs a collection
inline, and never bypasses dependency, planning, review, capability, or
acceptance checks. By default a non-loopback address is refused at startup; the
`allow_external` opt-in is the only exception, it never auto-enables from a
non-loopback `PRAECTOR_MCP` address, and a non-loopback bind that IS permitted by
`allow_external` additionally **requires a bearer token** (`[mcp] token` /
`PRAECTOR_MCP_TOKEN`) or the listener refuses to start before serving a single byte.

The tool/resource surface is **commandHelp-driven**: every CLI command maps to
exactly one MCP surface item, giving command/surface coverage parity (the CLI and
MCP surfaces cannot drift) rather than a claim of unrestricted behavioral parity. Leaf
commands appear as callable tools, and each command namespace plus the
launch-only `daemon` command appear as readable resources. Read-only commands
and pass-through queue writes (`task request`, `result submit`, `memory add`,
`decision add`, `task add-dependency`/`supersede`, `coordinator attention`,
`run`, `task retry`, `collection revise`) are always exposed, and each reuses
the identical gated `Store`/workspace method as the CLI, so policy, planning,
audit, cycle, and revision checks are never bypassed.

Privileged write tools — explicit-root project `init`/registration plus the
collection-finalizing `collection pr`, `collection accept`, and `collection
cleanup` — are **default-off** behind the independent
`privileged` opt-in. When disabled they are neither advertised nor callable, and
even when enabled the `pr`/`accept` tools only run the durable acceptance/PR
validation and return the resulting plan: they never push, merge, or otherwise
implicitly accept, while `cleanup` performs real worktree/branch removal and
`init` performs real project registration/filesystem changes. An MCP `init` call
requires an explicit **absolute** target `root_path` (relative paths, `.`, `..`,
and an empty value are refused) and never operates on the daemon process working
directory. Direct acceptance and external PR delivery remain
operator-side actions.

### Protocol and local-security contract

The listener implements a single MCP protocol revision and is honest about it: it
advertises only the revision it actually implements, and meets an `initialize`
request naming any other well-formed non-empty revision with a **counter-offer** —
a successful result advertising the implemented revision — rather than echoing the
client's request back as if it were supported (a JSON-RPC Invalid-params error is
reserved for a missing/empty/non-string/malformed version, the missing/empty edge
being a documented fail-closed hardening). On
every request after `initialize`, the client must send an `MCP-Protocol-Version`
HTTP header equal to that revision; a missing or unsupported header is rejected
with HTTP 400 (Praector does not implement — and therefore does not assume — any
older revision). `initialize` itself may omit the header.

When a bearer token is configured, it is enforced at a single pre-dispatch gate that
covers `tools/call`, `tools/list`, resources and the SSE `GET` identically, so no
request path bypasses it: a missing, malformed (non-`Bearer` scheme), or mismatched
token is rejected with HTTP 401 plus a `WWW-Authenticate: Bearer` challenge (RFC 6750
§3) before any handler runs, the credential is read **only** from the `Authorization`
header (never a query parameter or body), and it is compared with a constant-time full-
slice compare (`crypto/subtle`, no length pre-branch). The gate is active whenever a
token is set, **independent of the loopback/foreign flag** — a token set on a loopback
bind still 401s an unauthenticated request — and is inert when no token is set, leaving
that path byte-identical to the pre-token transport. The three request gates therefore
run in one deterministic order, identical for loopback and foreign clients and for both
`GET` and `POST`: **origin 403 → token 401 → version 400 → dispatch** (a request that
trips all three yields 403; a valid origin with no token and a bad version yields 401;
a valid origin with a good token and a bad version yields 400). `/health` is a separate
mux path outside this gate and stays strictly info-free (it returns only `ok`).

The listener also defends against DNS-rebinding and related local-listener attacks:
before any tool or resource handler runs, the request's Host/local-authority and (when
present) its `Origin` are validated as a loopback authority (localhost, a `127.0.0.0/8`,
or `[::1]` address, with a matching port); a foreign authority or Origin — or a literal
`null` / otherwise-opaque Origin that names no host to validate — is rejected with HTTP
403 (the first gate above). A request with no `Origin` (a non-browser client) is accepted
on the Host check alone. This is defense in depth on top of the authoritative socket-bind
gate that by default refuses to bind a non-loopback address (and, on a token-permitted
non-loopback bind, refuses to start at all without a token).

The `allow_external` opt-in relaxes **only this authority gate**, and only when
the effective bind address is genuinely non-loopback (`allow_external` **and** a
non-loopback `addr`; enabling it against a loopback `addr` is byte-identical to the
strict path above). A foreign server runs a reduced check instead: a request with
no `Origin` is dispatched, a literal `null` Origin is still rejected with 403, and
a non-empty `Origin` must still be `http`/`https` with its port matching the
request `Host` port. This reduced check is a **DNS-rebinding / CSRF-shaped
defense-in-depth control only** — it does not verify the caller's identity and is
**never authentication or access control**; the bearer-token gate is the caller-identity
control and stays fully enforced for foreign clients. Every other gate stays fully enforced
for foreign clients too: the `MCP-Protocol-Version` header requirement on both POST
and the SSE `GET`, the `privileged` opt-in, and the explicit-root/no-daemon-cwd
rules. Because these gates run above method dispatch, `GET` and `POST` cannot diverge.

MCP operations carry **no implicit daemon cwd**. Any tool whose domain operation
would otherwise infer a project from the working directory instead requires an
explicit `PRJ-*` project identifier or a resolvable `COL-*`/`T-*` durable id
(`praector_run` requires `project`; `status`, `graph`, `doctor`, `task list`,
`project show`, `memory add`/`list`, and `decision add` follow the same rule).
When only a `COL-*` id is supplied for a project-scoped operation such as `memory
list`/`add` or `decision add`, its owning project is resolved from the
collection's stored reference through a deterministic, fail-closed resolver — an
unknown or project-less collection is refused rather than silently inheriting the
daemon working directory. The
CLI keeps its cwd-based project discovery unchanged.

Resources advertise an accurate content type: JSON-backed resources (the profile
and project listings) advertise `application/json`, while CLI/help-text resources
advertise `text/plain`. The authoritative independent conformance check is an
official MCP client — the Inspector CLI (driven by
`TestMCPOfficialClientInteroperability` when `PRAECTOR_MCP_INSPECTOR` is set) or a
Tier-1 SDK. In addition, Praector's own in-process Go tests exercise the same contract — negotiation, the
header/Origin contracts, `tools/list`, `resources/list`/`read`, a safe read call,
and a safe durable queue-write — independently of the official-client oracle,
 though this coverage is not itself authoritative conformance.

### Server-initiated event stream (SSE)

In addition to the POST request/response surface, the listener serves an
**observation-only** server-sent-events stream so an MCP client can subscribe to
durable events instead of polling `status`/`graph`. This push surface targets the
**MCP 2025-06-18** revision (the current 2026-07-28 revision differs; that migration
is deferred roadmap work, not current conformance — see `ROADMAP.md`). It targets
2025-06-18 in **version scope, not conformance**: Praector does not claim to
implement every 2025-06-18 multi-stream rule, only the subset it wired here.

To open a stream, send `GET /mcp` with `Accept: text/event-stream` **and** the
`MCP-Protocol-Version: 2025-06-18` header. Four optional query parameters scope
what the connection receives; each also applies to a `Last-Event-ID` reconnect,
so a stream replays only its own scoped rows:

| Parameter | Applies to | Meaning |
| --- | --- | --- |
| `project=PRJ-*` | live + replay | Only events whose durable `project_id` matches. |
| `collection=COL-*` | live + replay | Only events whose durable `collection_id` matches. |
| `type=EVENT_TYPE` | live + replay | Only events with this exact `event_type`. No registry check: an unrecognised string simply matches nothing and returns an empty page (a known gap, recorded in `ROADMAP.md`). |
| `level=LEVEL` | live + replay | Only events whose `eventLevel(...)` rank is at or above `LEVEL`. Validated against `mcp.ValidLoggingLevel`; an **invalid value silently keeps the default `info`** rather than returning an error. |

Anchors: query-parameter read is `internal/praector/mcp_sse.go:216-221`; the
same `filter{project, collection, eventType}` is stored on the stream struct at
`internal/praector/mcp_sse.go:58-60`, applied to live fan-out by `matches()`
(`internal/praector/mcp_sse.go:323-335`), and passed into `Store.ListEvents` for
replay at `internal/praector/mcp_sse.go:292`; the level filter on replay lives
at `internal/praector/mcp_sse.go:313`.

Worked example — subscribe to a single collection (ad-hoc observation against a
loopback listener; **never** enable MCP on the operator's live daemon just to
gather evidence — use a scratch `PRAECTOR_HOME`/test-owned listener instead):

```bash
curl -NsG http://127.0.0.1:8765/mcp \
  -H 'Accept: text/event-stream' \
  -H 'MCP-Protocol-Version: 2025-06-18' \
  --data-urlencode 'collection=COL-...'
```

Add `-H 'Last-Event-ID: EVT-...'` to resume after a disconnect. When a bearer token
is configured, add `-H 'Authorization: Bearer <token>'` (the same header every MCP
request needs). Append
`--data-urlencode 'level=debug'` to also receive the muted `debug` event types
listed below, or `--data-urlencode 'type=TASK_FAILED'` to narrow to one type.

Behaviour and guarantees:

- A `GET` that does **not** advertise `text/event-stream` still receives **405**
  (the POST surface is byte-for-byte unchanged for non-streaming clients;
  `internal/praector/mcp/transport.go:64-67`). "Advertise" means content
  negotiation, not an exact string: the check
  (`internal/praector/mcp/transport.go:86-97`) accepts `text/event-stream` and
  honors the `*/*` and `text/*` wildcards. A plain `curl` or browser `GET` that
   names no `Accept` header at all is therefore sending `Accept: */*` and **does
   open the stream**; the 405 case is a `GET` whose `Accept` explicitly excludes
   SSE (an empty header, or only non-SSE media types). This widens nothing that
   the gates below refuse, because the `MCP-Protocol-Version` header, the
   bearer-token gate (when a token is configured), and the loopback Host/Origin
   authority check all run first on every `GET` path.
- A `GET` is authorized **identically to POST**: the loopback-authority gate
  (`internal/praector/mcp/transport.go:42-45`), the bearer-token gate
  (`internal/praector/mcp/transport.go`, the shared pre-dispatch check), and the
  `MCP-Protocol-Version` header requirement
  (`internal/praector/mcp/transport.go:72-74`) are enforced
  before a single byte is written (a `GET` has no JSON-RPC body; unlike POST's
  `initialize` header exemption its version gate refuses by status code: a
  present-but-wrong revision is a 400, a missing header is the spec's 405
  no-stream refusal, never a stream). The **complete GET refusal set** is:
  - **401** Unauthorized — when a bearer token is configured (`[mcp] token` /
    `PRAECTOR_MCP_TOKEN`) and the request presents no, a malformed, or a
    mismatched `Authorization: Bearer` credential; returned with a
    `WWW-Authenticate: Bearer` challenge. It runs at the same shared pre-dispatch
    gate as POST, so a `GET` that would otherwise 403/405/400 becomes a 401
    unless it first trips the stricter origin gate (order origin 403 → token 401
    → version/Accept), and zero stream bytes are written;
  - **405** Method Not Allowed — a `GET` whose `Accept` header excludes SSE (an
    empty header, or one naming only non-SSE media types; `*/*` and `text/*`
    count as advertising and open the stream), any `GET` while no
    `StreamHandler` is wired, or a `GET` carrying **no** `MCP-Protocol-Version`
    header at all — the connect-time stream official SDK clients open before
    `initialize` has negotiated a version; 405 is the 2025-06-18 "this server
    offers no SSE stream" answer, so such clients still connect and work fully
    over POST, they simply do not receive the observation stream;
  - **403** Forbidden — a foreign or literal-null/opaque `Origin` or a
    non-loopback `Host`. This is Praector's fail-closed policy layered on top of
    the socket-bind gate (DNS-rebinding / cross-origin defense). The Origin
    requirement itself matches the **2025-11-25** revision strengthening, or
    Praector's own policy, not a 2025-06-18 mandate;
  - **400** Bad Request — a `GET` whose `MCP-Protocol-Version` header names a
    revision this server does not implement, per the 2025-06-18
    Streamable-HTTP contract (on POST the same gate also refuses a *missing*
    header outside `initialize`);
  - **503** Service Unavailable — `http.StatusServiceUnavailable` with body
    `too many event streams`, returned by a single shared code path when either
    the concurrent-stream cap is reached **or** the hub is closed during daemon
    shutdown (`internal/praector/mcp_sse.go:224-227` and `tryRegister`
    `internal/praector/mcp_sse.go:266-279`). One shared code path, one status code:
    both triggers produce the same `503`, not two distinguishable refusals.
- A `200` response opens with headers `Content-Type: text/event-stream`,
  `Cache-Control: no-cache`, `Connection: keep-alive`, `X-Accel-Buffering: no`,
  followed by a `: connected` SSE priming comment (a comment, never a JSON-RPC
  frame) so the client observes the `200` immediately before any data frame
  (`internal/praector/mcp_sse.go:230-238`).
- **Operational limits** are compiled constants —
  `defaultMaxStreams = 64`, `defaultStreamBuffer = 128`,
  `defaultReplayLimit = 2000`, `defaultSSELevel = "info"`, `sseLoggerName =
  "praector"` (`internal/praector/mcp_sse.go:64-70`) — overridable only in
  tests, not via config or environment.
- **Security boundary.** Loopback binding plus, **when configured**, the shared
  bearer token (`[mcp] token` / `PRAECTOR_MCP_TOKEN`), the Host/Origin authority
  gate and the mandatory `MCP-Protocol-Version` header together are the security
  boundary. The bearer token is **transport authentication only** — it proves the
  caller holds the shared secret and is not authorization: presenting it grants no
  bypass of the review/acceptance/privileged/dependency gates. When no token is set,
  any local process that reaches the loopback listener can call it and subscribe to
  any collection's events. The `project` / `collection` / `type` / `level` query
  parameters and the `logging/setLevel` level filter are **delivery filters only**,
  never authorization or access control; do not describe them (or loopback binding)
  as stronger than they are. A token-gated loopback bind is the only posture where an
  unauthenticated local process is locked out at the transport. With the explicit
  `allow_external` opt-in on a **non-loopback** bind — which now also **requires a
  token** and refuses to start without one — every request must still present the
  bearer token, and the remaining Host/Origin/port checks are **CSRF/DNS-rebinding-
  shaped only and never authorization**; keep `[mcp] privileged = false`, prefer
  binding the **docker bridge IP over `0.0.0.0`**, and **do not** expose the listener
  through a public tunnel. (A production TLS/OAuth/authorization-server boundary
  remains deferred roadmap work.)
- Each SSE frame carries **only** a JSON-RPC `notifications/message` — a
  JSON-RPC **response** is never written on the stream. The SSE `id:` line is
  the durable `EVT` id (so a reconnect can pass it back as `Last-Event-ID`),
  `event:` is `message`, and the `data:` body is the `notifications/message`
  JSON with `logger: "praector"` and `data` keys **exactly**
  `{event_type, event_id, project_id, collection, task, attempt, created_at}`
  (`internal/praector/mcp_sse.go:355-378`). There is no `collection_id`,
  `task_id`, or `attempt_id` key name on the wire — the internal Go struct uses
  those names, but the emitted JSON uses the shorter forms above.
- The stream is **read-only and observation-only**: it never implies a mutation
  happened, never launches a scheduler or process, and never bypasses
  policy/review/acceptance (`collection pr`/`accept` remain plan-only here too).
- Fan-out is **non-blocking**: a slow, stalled, or vanished client at most loses
  its own messages and has its own stream closed; it never blocks `Store.Event()`
  or starves another consumer.
- Reconnect with **`Last-Event-ID`** (the HTTP GET header, whose value is the
  SSE `id:` line's durable `EVT` id) **replays** that stream's missed rows
  strictly after the resolved `(created_at, id)` cursor from the durable
  `events` table, applying the same connect-time `project`/`collection`/`type`
  scope and the effective `level`, and **deduped by id**. The replay is
  **fail-closed**: an absent or unresolvable last id replays nothing rather
  than guessing a cursor (`internal/praector/mcp_sse.go:284-291`).
- **Level semantics.** The valid level domain is the eight RFC 5424 levels
  (`debug`, `info`, `notice`, `warning`, `error`, `critical`, `alert`,
  `emergency`; `internal/praector/mcp/protocol.go:72`). The default effective
  level on a fresh stream is `info`. There are **two different mechanisms with
  different scope**:
  - `?level=` is **per-connection** and is validated with
    `mcp.ValidLoggingLevel` (`internal/praector/mcp_sse.go:219-221`). An invalid
    value is silently ignored; the stream keeps the `info` default rather than
    failing.
  - `logging/setLevel` is a JSON-RPC method whose server-side handler calls
    `sseHub.SetLevel`, which loops over every active stream and stores the new
    rank on each (`internal/praector/mcp_sse.go:147-162`). It is therefore an
    **all-streams broadcast** — exact for a single observer, last-writer-wins
    across many concurrent subscribers. An invalid level parameter is rejected
    with JSON-RPC Invalid Params `-32602` at the protocol layer, which is a
    spec-mandated behavior of the targeted revision. Per-connection `setLevel`
    would require session identity that `mcp.LoggingProvider` does not
    currently carry; the 2025-06-18 spec leaves the method's scope
    unspecified, so this broadcast is a Praector implementation decision rather
    than a spec mandate. Deferred as roadmap work.
- **Event-type → level mapping (rule, not just examples).** `eventLevel` is a
  fixed `switch` (`internal/praector/mcp_sse.go:384-402`) whose `default:`
  branch returns `debug`. Consequence: **any emitted event type not explicitly
  listed in that map is `debug`**, therefore **muted at the default `info`
  level**; a subscriber that needs to see it must request `?level=debug` (or
  issue `logging/setLevel` at `debug`). The explicitly-listed set covers, at
  `error`: `IMPLEMENTATION_WORKSPACE_VIOLATION`, `READ_ONLY_CAPABILITY_RETRY`;
   at `warning`: `CRITIC_REVALIDATION_REQUIRED`, `COLLECTION_BLOCKED`,
   `TASK_FAILED`, `PLAN_REVIEW_CYCLE_REPAIRED`, `PLAN_REVIEW_REPAIR_CREATED`,
   `LEGACY_DEPENDENCY_CYCLE_REPAIRED`, `PLANNED_REVIEW_CARRIED` (a passing
   coordinator-planned review's coverage-carry heal), `ESCALATION_EXHAUSTED`
   (the terminal collection-block escalation cap), `ESCALATION_FANOUT_TRUNCATED`
   (an escalation-hatch fan-out capped per caller, names the caller and the
   dropped question count); at `info`: `COLLECTION_COMPLETE`,
  `COLLECTION_ACCEPTED`, `COLLECTION_PR_RECORDED`, `COLLECTION_PR_UPDATED`,
  `COLLECTION_REVISION_SATISFIED`, `COLLECTION_ENTRYPOINT_RECOVERED`,
  `TASK_COMPLETE`, `TASK_INTEGRATED`, `TASK_SUPERSEDED`,
  `TASK_MANUAL_RETRY_CREATED`. Everything else the store actually emits is
  `debug`/muted by default.
  - Derived emitted-but-muted list (current tree; re-derive with the command
    below). Note: two names in the level map (`PLAN_REVIEW_CYCLE_REPAIRED`,
    `PLAN_REVIEW_REPAIR_CREATED`) have no emission site in this tree, and three
    emitted names (`PLAN_REVIEW_COORDINATOR_CYCLE_REPAIRED`,
    `PLAN_REVIEW_DEPENDENCY_CYCLE_REPAIRED`, `PLAN_REVIEW_REPAIR_REQUESTED`)
    are **not** in that map and therefore fall through to `debug`.
    `ATTEMPT_FINISHED`, `COLLECTION_CREATED`, `COLLECTION_REVISION_REQUESTED`,
    `CONFIG_BASIS_UNAVAILABLE`, `COORDINATOR_ATTENTION_REQUESTED`,
    `COORDINATOR_FINALIZED_AFTER_PLAN_REVIEW`, `CRITIC_PLAN_BASELINE`,
    `DELIVERY_POLICY_ENFORCED`, `DEPENDENCY_CYCLE_QUARANTINED`,
    `DEPENDENCY_CYCLE_REJECTED`, `DIRECTIVE_TRACEABILITY_EMPTY_HARVEST`,
     `DIRECTIVE_TRACEABILITY_GAP`, `EXPLORE_REQUIRED`, `EXECUTOR_ERROR`,
    `PLANNING_POLICY_ENFORCED`, `PLAN_REVIEW_CALLER_DEPENDENCY_IGNORED`,
    `PLAN_REVIEW_COORDINATOR_CYCLE_REPAIRED`,
    `PLAN_REVIEW_DEPENDENCY_CYCLE_REPAIRED`,
    `PLAN_REVIEW_FLOOR_HELD`,
    `PLAN_REVIEW_IMPLEMENT_DEPENDENCIES_IGNORED`,
    `PLAN_REVIEW_REPAIR_REQUESTED`, `PLAN_REVIEW_REUSED`,
    `POST_REPAIR_REVIEW_CREATED`, `PREFLIGHT_FLOOR_HELD`,
    `PREFLIGHT_FLOOR_STAGED`, `RECONCILIATION_REQUIRED`,
     `REDUNDANT_PLAN_REVIEW_COLLAPSED`, `REPAIR_LINEAGE_BACKFILLED`,
     `RESEARCH_CAPABILITY_REQUIRED`,
    `RESEARCH_CONSISTENCY_REVALIDATION_REQUIRED`, `RESEARCH_REQUIRED`,
    `REVIEW_LINEAGE_REPAIRED`, `REVIEW_PROTOCOL_RETRY`, `REVIEW_REPAIR_CREATED`,
    `SESSION_STARTED`, `TASK_COMPLETION_DEFERRED`, `TASK_CREATED`,
    `TASK_INPUT_LINEAGE`, `TASK_REQUESTED`, `TASK_RESULT_SUBMITTED`. Whether
    promoting any of these to `info` is warranted is recorded in `ROADMAP.md`;
    none is promoted here. Note that `PLANNING_POLICY_ENFORCED` carries a
    `gate_derivation` payload field describing which planning gates were set
    (`internal/praector/scheduler.go:993`).
  - Reproducible enumeration command (union of `.Event(...)` /
    `emitEvent(... EventType: "...")` call sites plus inline `INSERT INTO
    events` string literals and the `statusTaskEvent`/`statusCollectionEvent`
    functions):

    ```bash
    {
      git grep -h -E 'Store\.Event|\.Event\(|emitEvent' -- 'internal/praector/*.go' \
        | grep -oE '"[A-Z][A-Z_]{3,}"'
      git grep -h "INSERT INTO events" -- 'internal/praector/*.go' \
        | grep -oE "'[A-Z_]{4,}'" | tr -d "'" | sed 's/^/"/;s/$/"/'
      git grep -A 12 'func statusTaskEvent\|func statusCollectionEvent' \
        -- 'internal/praector/*.go' | grep -oE '"[A-Z_]{4,}"'
    } | sort -u
    ```

    Subtract the levels listed above to derive the currently-muted set. Static
    grep can miss dynamically-composed type strings, so a reviewer should
    re-derive rather than trust this list across releases; treat it as derived
    from the current tree, not settled fact.

The `praector events [TARGET]` CLI command remains the no-daemon way to read the
same durable log by hand (`docs/CLI.md`) and is the right choice when no daemon
is running or when the caller is a short-lived worker session that cannot hold
an SSE connection open across a process boundary.

## Observe work

Project/Collection status:

```bash
praector status
praector status COL-...
```

Graph:

```bash
praector graph COL-...
```

Tasks:

```bash
praector task list --collection COL-...
praector task show T-...
```

Results:

```bash
praector result show T-...
```

Logs:

```bash
praector logs T-... --tail 120
praector logs COL-... --tail 50
```

Because log paths are recorded before OpenCode launches, live Attempts can be inspected while they are running.

Managed OpenCode prompts are streamed over stdin rather than placed in the child process argument vector. This keeps large exploration/research/critic envelopes intact without hitting operating-system argv limits; Praector closes stdin after writing so headless OpenCode observes EOF deterministically. Attempt logs retain prompt byte count and SHA-256 and record `prompt_transport=stdin`.

## Inspect the durable event log

The `events` command reads the durable `events` table **directly from the store**, so it works with no daemon running:

```bash
praector events COL-... --type COLLECTION_CREATED
praector events COL-... --since CURSOR --limit 50
praector events T-... --type TASK_FAILED
```

Rows are returned oldest-first by `created_at` then `id`. Each page prints a `next_cursor`; pass it back unchanged as `--since` for the next page (an exclusive composite cursor, so paging never repeats or skips a row). A project-scoped read (`praector events --project PRJ-...`) is always bounded by `--limit`. See [CLI](CLI.md#events) and [State and Recovery](STATE_AND_RECOVERY.md#events).

A scope id you supply must name something that exists: `praector events` exits `1` with the same `collection/task/project not found` message the other read commands print, so a mistyped id in a `--since` paging loop is an error rather than a page that looks empty because the target was wrong. A `--project`/`--collection` pair where the collection is not owned by that project is rejected the same way. An existing scope with no matching events is still an empty, successful page with no `next_cursor`, which is the only output that legitimately means "nothing happened yet".

## Understand `BLOCKED`

A Collection becomes `BLOCKED` when incomplete work remains but no Task is currently executing or runnable and no durable harness Session for the Collection is still running. A parent Task may briefly be `WAITING` while its OpenCode Session finishes; that state remains `RUNNING`, not `BLOCKED`.

Inspect:

```bash
praector status COL-...
praector graph COL-...
praector logs COL-... --tail 150
```

Common causes:

- failed Task exhausted retries;
- unresolved dependency;
- integration conflict;
- coordinator/worker harness error;
- graph repair needed.

The durable graph remains available for inspection/repair.

**The holding predicate is named, not guessed.** For a coherent (post-cutoff) Collection that stays `BLOCKED`, `praector status`/`collection show` print a `blocked by:` line and the stuck-floor `Coordinator attention`/`STUCK_FLOOR_ATTENTION` event carry a named reason — `COVERAGE_GAP` (naming the un-covered implementation ids), `OPEN_REVISIONS`, `CRITIC_STALE`, or `DELIVERY_POLICY` — projected from the same terminal-decision cores that decide the state (never a speculative "recovery or floor-predicate bug" guess). To see the repair carry edges that the coverage rule depends on, run `praector graph COL-... --edges` (the `verifies` edges), so you never need raw Dolt SQL to tell a genuine coverage gap from an open revision or a stale critic. A `COVERAGE_GAP` naming an implement whose only review is a failed one is exactly the repair-lineage shape the backfill sweep heals (per-Collection at most once per 30s since Phase 3.6, always on the first tick after a daemon restart); a `COLLECTION_BLOCKED_REASON` payload on the attention names the same thing.

## Run one reconciliation cycle

Useful after installing a fix or recovering local state:

```bash
praector daemon --once
```

This performs startup recovery/reconciliation and runs available work until no runnable work remains.

## Inspect a completed Collection

```bash
praector collection show COL-...
praector collection diff COL-... --stat
praector collection diff COL-...
```

Also inspect the Git branch if useful:

```bash
git log --oneline --decorate praector/collections/<collection-id> -20
```

Your original checkout should remain clean unless you intentionally modify it.

## Revise a completed Collection after human acceptance feedback

A `COMPLETE` Collection is still unaccepted work until it is merged into the base branch. If operator/human review finds a concrete defect, reopen the same durable Collection:

```bash
praector collection revise COL-... \
  --reason "Concrete defect and required correction"
```

This creates an `OPEN` durable revision and a fresh coordinator task. The revision is satisfied only after post-revision implementation work is independently reviewed with `verdict=pass`; merely documenting or downgrading a defect cannot close it. Use `--detach` to queue the revision for the daemon.

Do not use `revise` after acceptance. Accepted history is immutable; create a new Collection for follow-up work.

## Open a pull request for a completed Collection

For the normal GitHub workflow:

```bash
praector collection pr COL-... --dry-run
praector collection pr COL-...
# when an existing open PR should receive regenerated Praector copy:
praector collection pr COL-... --refresh-copy
```

Praector validates the reviewed Collection, selects the Collection integration branch as head, pushes it to the configured/selected remote, and creates or reuses the GitHub PR through `gh`. Use `--draft`, `--title`, `--base`, `--remote`, or `--open` when needed.

PR copy is deterministic and review-oriented: completed implement workers should submit `pr_title`, `pr_summary`, plus 3–8 concise `changes` bullets. `collection pr` uses those verbatim where available. These fields should describe reviewer-facing behavior and scope, not source line numbers, helper/regex inventories, or file-by-file implementation prose. Older Collections without explicit PR metadata are still supported; Praector derives behavioral change bullets from durable findings/evidence where it can do so conservatively, adds test/documentation bullets only when the stored result supports them, and renders independent review evidence as compact pass/test/scope facts while preserving raw commands in `praector result show`.

Rerunning is idempotent. If a PR already exists for the Collection branch, Praector records/reuses it rather than creating another. Existing open PR bodies are preserved by default so human edits are not silently overwritten; use `--refresh-copy` when Praector should replace the body with regenerated deterministic copy. After `praector collection revise` completes fresh reviewed work, rerun `collection pr` to push the updated integration branch into that same open PR.

The PR command does not perform direct acceptance. If GitHub eventually merges the PR, `praector collection accept COL-...` can record the already-contained acceptance afterward.

## Base freshness (origin fetch at Collection start)

When a Collection's integration branch is **first created**, Praector runs one bounded,
non-interactive `git fetch <remote> <base>` through the Git workspace layer and, on a
successful fetch, seeds the integration branch from the freshly-updated
`refs/remotes/<remote>/<base>` instead of the local base branch. This is the single fetch
site: it never runs again for that Collection, so an in-flight Collection's base and each
task's durable `base_commit` can never move mid-Collection. The fetch resolves the remote
through the one shared precedence ladder that PR delivery also uses (`branch.<base>.remote`
config, then `origin`, then a single configured remote); on the base-fetch side an
unresolvable remote fails soft to "no remote configured" (no fetch, no event). A project with
**no configured remote** is unaffected: no fetch runs, no event is recorded, and every emitted
surface stays byte-identical to before.

The result is made visible with identical wording in the four places a merge/delivery decision
is already read — the `collection pr` / `--dry-run` output, the persisted `pr_plans` row, the
PR body footer, and the acceptance output (`praector collection accept` and the MCP
`collection accept` tool, which is the last thing an operator reads before clicking merge) — as
a single `Base freshness:` line carrying the outcome, a fetched-at timestamp/ref age, and both
drift counts (upstream-ahead `git rev-list --count
<base>..refs/remotes/<remote>/<base>` and the issue-literal local-ahead
`git log --oneline refs/remotes/<remote>/<base>..<base>`), followed by a short capped
`git log --oneline` listing. It is computed exactly once per operation and rendered verbatim by
one shared helper — no surface reformats it or issues network to render it, and on the
acceptance side it is purely reporting: it never changes the ff-only/no-ff computation and never
blocks an acceptance. The four persisted outcomes render distinctly:

- `fresh` — the local base is level with its remote-tracking ref (both drift counts 0).
- `stale` — the local base diverges from `refs/remotes/<remote>/<base>` in either direction;
  a remote-tracking ref that exists but carries no `fetch:` reflog entry renders inside
  `stale` with an explicit `never-fetched` qualifier (there is no fifth outcome).
- `fetch_failed` — either the origin fetch was attempted and did not complete (unreachable URL,
  missing ref, auth failure, or the bounded timeout), or no fetch was ever attempted against a
  configured remote (no `BASE_FETCH*` event and no fetched ref — e.g. the knob resolved off, or
  a remote that has never been fetched). In the attempted-and-failed case Praector prints a
  loud `WARNING:` to stderr and records a durable `BASE_FETCH_FAILED` audit event with a
  redacted, capped error tail; in the never-attempted case it records nothing. In both the
  persisted outcome label stays `fetch_failed` (the four-label contract holds) while the
  rendered text is truthful: it says "fetch did not complete" only when a fetch actually ran and
  failed, and "fetch not attempted (no fetch was issued)" when none was, so it never claims a
  completed or failed fetch that did not happen. Praector then continues exactly as before
  against the last known base ref; neither case ever fails or blocks a Collection. A successful
  fetch records a `BASE_FETCHED` event.
- `no_remote` — no remote is configured. This is a no-op: no freshness line is emitted at
  all, so the text is byte-identical to today.

The rendered text for the two warn-adjacent cases looks like:

```text
Base freshness: stale - origin/main last fetched 2026-12-20T15:13:30Z (3h ago), upstream +2, local -0:
  a1b2c3d Merge unrelated upstream change
  ...
Base freshness: fetch_failed - origin/main fetch did not complete: fatal: unable to access '...': Could not resolve host; continuing with the last known base ref
```

A credential-bearing remote URL is always redacted before it reaches any durable or public
surface (the plan row, the PR body, or the event payload).

The behavior is gated by exactly one project knob, `[capabilities] base_fetch` (default
`true`, stored in the durable Project config), with a single environment override
`PRAECTOR_BASE_FETCH` that wins over the file in the same truthy/falsey posture as the other
`PRAECTOR_` overrides (truthy forces on, falsey forces off, an empty or unrecognized value
leaves the file setting untouched). To pin fetching off, set `base_fetch = false` in the
project marker or export `PRAECTOR_BASE_FETCH=0`.

## Accept a completed Collection

Recommended sequence:

```bash
praector collection diff COL-... --stat
praector collection accept COL-... --dry-run
praector collection accept COL-...
```

Default target is the Project base branch.

Acceptance verifies:

- Collection `COMPLETE`;
- explicit passing independent review for implementation work;
- clean Collection integration worktree;
- clean target worktree;
- safe fast-forward by default.

### Diverged target

If `main`/`master` advanced independently, default acceptance refuses.

Inspect the divergence. If an explicit merge commit is intended:

```bash
praector collection accept COL-... --no-ff
```

### Accept another target

```bash
praector collection accept COL-... --target develop
```

### Accept and cleanup

```bash
praector collection accept COL-... --cleanup
```

Also delete merged Praector branches:

```bash
praector collection accept COL-... --cleanup --delete-branches
```

See [WORKSPACES.md](WORKSPACES.md#acceptance) for exact Git semantics.

## Cleanup later

```bash
praector collection cleanup COL-...
```

Delete safe merged branches too:

```bash
praector collection cleanup COL-... --delete-branches
```

Before acceptance, worktree-only cleanup requires explicit force:

```bash
praector collection cleanup COL-... --force
```

This is not equivalent to accepting the work.

### Reading the cleanup output

When you pass `--delete-branches`, cleanup first prints its byte-stable summary
(`Cleaned worktrees: N, branches: N` on the MCP surface, and the
`Cleaned worktrees: N` / `Deleted merged branches: N` lines on the CLI). Because the
merged-branch guard only deletes a branch that already resolves and is an ancestor of
the target (the acceptance target, or the project base branch otherwise), a branch that
is **not** merged is intentionally left in place. When that happens the output appends a
single line, for example:

```text
Skipped branch deletions: praector/tasks/col-…/t-… (not merged into target), praector/collections/col-… (protected or refused)
```

The reason categories are small and explicit: `not merged into target` means the branch
is not yet an ancestor of the target; `protected or refused` means `git branch -d`
declined it or the reference could not be resolved. **A zero in the summary, or a listed
skip, is legitimate** — it means a branch was requested for deletion but kept by the
safety guard, not that binding failed. If you did not request `--delete-branches`, no
skip line is printed at all, and `collection cleanup` still prints `Nothing to clean.`
only when there is genuinely nothing removed and nothing skipped. All three cleanup
paths — the MCP tool, `collection accept --cleanup`, and standalone `collection
cleanup` — report skips with identical wording. This path never force-deletes and never
touches a remote branch.

For the related daemon-deployment caveat, the primary remedy for the container zombie
process issue remains giving the container a real init (e.g. Compose `init: true`);
Praector's `DOLT_DISABLE_EVENT_FLUSH` startup helper is only-if-unset insurance and does
not replace that.

## Cutting a release

Releasing is an explicit operator action. There is no merge-triggered,
tag-triggered, or scheduled release automation: the only entry point is the
repository's `Release` workflow, dispatched by hand.

From the GitHub UI: **Actions → Release → Run workflow**, on `main`, with either

- `bump` = `patch` | `minor` | `major` (default `patch`), or
- `version` = an exact `X.Y.Z`, which **overrides** `bump` when non-empty.

Or from a terminal:

```bash
gh workflow run release.yml -f bump=patch        # or: --f version=1.2.3
gh run watch                                      # follow the dispatched run
```

The job is a single `ubuntu-latest` run that, in this order:

1. checks out `main` and reads the target `X.Y.Z` from the `Version` constant in
   `internal/praector/version.go` plus the bump, or takes the explicit
   `version` input (validated against `^[0-9]+\.[0-9]+\.[0-9]+$` before it is
   used, and passed only through environment indirection, never interpolated
   into a command);
2. runs the re-run guard described below;
3. applies `make release-bump VERSION=X.Y.Z` to the working tree only;
4. runs `make check` — this **is** the CI for the release commit (see the
   self-trigger note below), then `make build-all` and `make release-package`,
    which yields the six `praector-X.Y.Z-<os>-<arch>` archives (`.tar.gz` for
    Linux/macOS, `.zip` for Windows, each containing the binary, `LICENSE`, and
    `README.md`) plus `SHA256SUMS.txt`, and confirms `sha256sum -c` passes and
    the built binary reports the tagged version. Five of the six archives also
    carry the pinned Dolt sidecar at `bin/dolt` (`bin/dolt.exe` on Windows) plus
    its license text as `LICENSES.dolt`; the `windows-arm64` archive is unchanged
    (no upstream Dolt asset), so packaging a release now needs network access to
    the public Dolt GitHub release assets (no token). The pinned version and the
    five per-platform checksums live in `DOLT_VERSION`.
5. extracts this version's CHANGELOG section;
6. commits the two changed files as `Release X.Y.Z`, tags that commit `vX.Y.Z`,
   and pushes `main` then the tag — the **final** mutation of the run;
7. publishes with `gh release create vX.Y.Z -F <changelog-section.md>
   --verify-tag` plus the six archives and `SHA256SUMS.txt`, authenticated by
   the built-in `GITHUB_TOKEN` (there is no install-`gh` step and no PAT).

Because everything up to step 6 is local, any earlier failure leaves `main` and
every tag byte-untouched. A rejected (non-fast-forward) push aborts at step 6
before any release exists.

The two Makefile targets are the same ones the workflow calls, so a release can
be rehearsed locally without publishing anything:

```bash
make release-bump VERSION=1.2.3   # working tree only; refuses a silent no-op
make release-package VERSION=1.2.3
git checkout -- internal/praector/version.go CHANGELOG.md
```

`release-bump` deliberately exits nonzero — changing nothing — when the target is
not an exact `X.Y.Z`, when `CHANGELOG.md` has no `## Unreleased` header to rename,
when the target is already fully applied (both the `Version` constant and the
bracketed CHANGELOG section), or when neither file would change. It never
commits, tags, or touches `go.mod`.

### Re-run and partial-failure semantics

Two dispatches must never both push `main`, so the workflow serializes them
(`concurrency: release`, `cancel-in-progress: false` — cancelling mid-push would
itself be a half-published release) and guards before writing anything. Every
guard is a **remote** query: `actions/checkout` at the default `fetch-depth`
fetches no tags, so `git tag` would tell the job nothing.

- Tag `vX.Y.Z` already exists on origin → abort. A duplicate dispatch is a
  no-op, not a second bump.
- `main`'s tip is a `Release X` commit whose `vX` tag is missing → abort. This
  is the half-published state from a run that died between the two pushes. It is
  detected from the commit **shape**, not from the computed target: after such a
  push `version.go` already reads `X`, so a `patch` dispatch would otherwise
  compute `X+1` and quietly move `X`'s changelog section under the wrong tag.
  Refusing here is intentional — recover it by hand rather than re-dispatching.
  A transient tag-push rejection no longer leaves this state: the tag push is
  retried and self-heals whenever the ref in fact landed at the release commit,
  so the half-published shape only survives a persistent failure past the retries.
- `main` already sets `Version` to the target **and** already carries that
  version's renamed CHANGELOG section, but the tag is missing → abort. (A target
  that merely equals the current `Version` constant with the section still under
  `## Unreleased` is a legitimate pending release, not a partial one — that is
  exactly the shape of the first release.)
- `main` moved between checkout and guard → abort rather than bump a stale base.

What each crash point means:

| Failure | State | Action |
| --- | --- | --- |
| Anything before the push | `main` and tags untouched | fix and re-dispatch |
| Rejected `main` push | nothing published | re-dispatch once `main` is current |
| `main` pushed, tag push transiently rejected | release commit on `main`, tag not yet landed | the tag push self-heals: it retries up to 3 times and, when the ref in fact resolves to the release commit on `origin` (an `already exists` outcome or GitHub's ref-created-but-push-reported-failure case), it continues to publish with no manual step. The main push itself is never retried |
| `main` pushed, tag push failed on all retries | release commit on `main`, no tag | tag that commit and finish by hand (below); do **not** re-dispatch. A same-named tag resolving to a different commit is treated the same way (not transient): the run aborts rather than publish the wrong object |
| Tag pushed, `main` not | tag exists, `main` unchanged | the guard blocks re-dispatch; merge or reset `main` onto the tagged commit, then publish by hand |
| Publish failed | commit and tag both on `main` | publish by hand (below) |

Only the **tag** push is wrapped in that bounded retry: the `main` push stays
single-shot because a non-fast-forward rejection is not transient and retrying it
could double-publish. The retry's "did it land?" test is one SHA-precise predicate
— the remote tag must *peel* to the commit now at `HEAD`, not merely exist by name
— so an `already exists` outcome and GitHub's occasional "ref created but push
reported failure" both self-heal to a successful continue, while a same-named tag
pointing at a different object is refused rather than published by
`gh release create --verify-tag` (which only checks existence). Each self-heal
path emits a distinct Actions annotation, so a recovered run is still auditable in
the Actions log.

`gh release create` is itself non-atomic (draft, upload assets, publish), so a
publish failure can leave a draft or a partial asset set. Recovery is the same
command the workflow runs — the commit and tag are already correct, so no new
release work is needed:

```bash
git fetch --tags origin
git switch -c recover-vX.Y.Z "vX.Y.Z"
make release-package VERSION=X.Y.Z
awk -v v=X.Y.Z '
  BEGIN { bracketed = "## [" v "]"; bare = "## " v; started = 0 }
  started && /^##/ { exit }
  !started && (substr($0, 1, length(bracketed)) == bracketed \
    || (substr($0, 1, length(bare)) == bare \
        && (length($0) == length(bare) || substr($0, length(bare) + 1, 1) ~ /[[:space:]]/))) { started = 1 }
  started' CHANGELOG.md > notes.md
gh release create "vX.Y.Z" -F notes.md --verify-tag \
  dist/release/praector-X.Y.Z-*.tar.gz dist/release/praector-X.Y.Z-*.zip \
  dist/release/SHA256SUMS.txt
```

The extractor is the same positional, format-robust one the workflow uses: it
accepts either the newer `## [X.Y.Z] - YYYY-MM-DD` heading or an older bare
`## X.Y.Z` heading, and stops at the next `^## ` line, because the file's
history mixes both spellings.

If a draft was left behind, `gh release edit "vX.Y.Z" --draft=false` publishes
it; `gh release delete vX.Y.Z --yes` (which never deletes the tag unless
`--cleanup-tag` is passed) clears the way for a clean retry.

### Why release is one job (GITHUB_TOKEN self-trigger)

Events created with the repository `GITHUB_TOKEN` deliberately do **not** start
new workflow runs. The tag created here never fires a tag-triggered workflow,
and pushing the release commit never fires `CI`. That is why build, package, and
publish all live inside this one dispatched job and why the job runs `make check`
itself. Splitting publish into a tag-triggered workflow would silently never
run, and introducing a PAT to force a re-trigger is not an acceptable fix.

The job holds `contents: write` for the push and the publish. `GH_TOKEN` is
exported only to the publish step; the checkout action does persist the token
into the git config for the whole job, so the exposure is documented here rather
than pretended away. Splitting the job would duplicate the build, and is
deferred, not ignored.

### Operator preconditions and CI notes

- The hosted repository must let the workflow push directly to the default
  branch. Branch protection that blocks pushes (or requires a PR) makes the
  release push fail with a clear error. The workflow never changes repository
  settings.
- Both workflows pin `go-version: "1.23"` to match `go.mod`. That pin is past
  upstream Go security support and is **not** in the runner tool-cache, so
  `setup-go` downloads it (CI therefore needs network). It is deliberate for
  reproducibility; bump it consciously.
- `CI` runs `make check` on ubuntu plus the native smoke checks directly on
  macOS and Windows, because GNU make is not preinstalled on `windows-latest`
  and is not manifest-guaranteed on `macos-latest`. CI installs no dolt: the
  real-dolt conformance tests self-skip when it is absent.
- `make release-package` fetches the pinned Dolt sidecar from the public GitHub
  release assets, so the release job needs network to `github.com` (no token,
  no new permission). The version and the five per-platform sha256 digests are
  pinned in `DOLT_VERSION`; no path ever fetches Dolt "latest". To bump, edit
  the `version=` tag there, refresh the five digests from that release, and
  re-run `make release-package`. A fetch or checksum mismatch fails the step
  loudly with no partial archive, so a re-dispatch simply retries.
- `CI` cancels superseded runs for pull-request ref groups only, and both
  workflows keep least-privilege permissions (`contents: read` for CI,
  `contents: write` for release, with no extra scopes and no
  `pull_request_target`/`workflow_run` trigger anywhere).
- The first release after this automation lands has a specific quirk: the
  `Version` constant already reads the version whose notes still sit under
  `## Unreleased`. Pass the explicit `version` input for that first dispatch (the
  version currently in `version.go`) so the tag, the notes, and the release body
  all agree, instead of a default `patch` bump that would move the already-shipped
  work under the next version's heading. There is deliberately no special
  code path for this — the explicit `version` input is the mechanism.

## Memory and decisions

Accepted project memory:

```bash
praector memory add \
  --scope project \
  --state accepted \
  --kind constraint \
  --text "Never log PHI"
```

Inspect:

```bash
praector memory list --state accepted
praector memory list --state candidate
```

Decision:

```bash
praector decision add \
  --statement "Use tenant-scoped SAML configuration" \
  --rationale "Existing identity boundary is tenant scoped"
```

If another external memory layer is attached to OpenCode, remember that it is independent of Praector's own Dolt memory. Disable external memory when you need to isolate/test Praector's memory behavior specifically.

## Deterministic planning gates

Praector enforces a scheduler-level planning policy floor. The coordinator may still choose extra planning specialists, but it cannot waive a required gate by calling it ceremony. Once an `implement` task exists, Praector classifies the Collection objective using deterministic risk signals.

Current mandatory triggers include non-trivial implementation requests, security/authentication/credential-sensitive work, stateful/rate-limit/concurrency behavior, persistence/schema/migration work, destructive/irreversible changes, and external provider/gateway or external-contract changes. A non-trivial implementation request requires `plan_review`; external integration/contract changes also require a `critic`. Clearly trivial documentation-only edits remain ungated. Delivery classification recognizes both imperative wording (`Add ...`) and common conversational requests such as `I'd like to add ...` or `Can you fix ...`.

**Risk gates fire from the detected risk category, not the objective's verb.** Each detected category (security, network trust boundary, external protocol/standard, external integration, external contract) now enables the gate that category justifies — `external_conformance`, `threat_model` (which feeds `plan_review`), and the integration-sensitive critic — even when the objective is phrased as a noun phrase or in the passive voice ("The auth bypass in the token check requires correction" gets the same threat-model/plan-review gate as "Fix the auth bypass"). Genuinely implementation-ceremony terms stay verb-based on purpose: the `plan_review` `implementation and not trivial_docs` term, the `delivery_policy.implementation_required` classification, and the research freshness triggers, so descriptive/trivial prose is not turned into plan-review theater. `explore` is de-verbed to `implementation OR any risk category recorded` (never unconditional). This widening is **forward-scoped**: collections created on or after the `GateCoherenceCutoff` date use the coherent category-derived gates, while collections created before it keep the historical verb-ANDed gates at every enforcement seam (scheduler staging, the claim gate, COMPLETE reconciliation, submit-time oracle strictness, and acceptance critic-stale) so pre-existing work is never retroactively re-gated or reopened. `praector collection show` reports the resolved `planning_policy` (the audit surface), and the `PLANNING_POLICY_ENFORCED` event carries an additive `gate_derivation` field (`category` vs `verb_legacy`).

**The plan-review claim floor is an artifact invariant, so a classifier miss is visible rather than silent.** Independently of the classifier, an implement in a coherent (post-`GateCoherenceCutoff`) Collection is never claimable until the Collection's latest non-cancelled/non-superseded `plan_review` reaches a terminal `COMPLETE` **with a passing verdict**; the floor holds it via the same claim seam and releases without the policy path's research/traceability/fingerprint/edge/coordinator extras. The scheduler also auto-stages the missing final plan review for a write-bearing collection even when all four gates classified false, and a `WAITING` coordinator (control already handed off) no longer suppresses that staging. When a claim is held by the floor rather than by the policy path, the store emits a dedicated `PLAN_REVIEW_FLOOR_HELD` event (with `hold_kind=plan_review_floor`) on the refusal, so an operator can tell why a `READY` implement is not starting: a policy-held claim shows up under `PLANNING_POLICY_ENFORCED`/the policy path, a floor-held claim under `PLAN_REVIEW_FLOOR_HELD`. A `COMPLETE verdict=fail` review does not release the floor at all: the floor requires the same passing verdict the policy path requires, and the fail-review repair lineage's newer (nonterminal) review is a second, independent hold. Pre-cutoff collections keep the exact pre-floor behavior.

**The preflight symmetry floor closes the gate-free twin of that classifier miss.** The plan-review floor made a final review a graph invariant, but a coherent write-bearing collection whose four gates all classified false could still gate write work on plan-review evidence alone with **zero** preflight evidence. Now the same mode branch also enforces a preflight floor: for such a collection the scheduler stages the canonical `explore` + `critic` preflight (parented to the generation coordinator, with the final `plan_review` taking the critic as a prerequisite) and records a `PREFLIGHT_FLOOR_STAGED` event — never reusing `PLANNING_POLICY_ENFORCED` on that path — while the store holds the implement with a `PREFLIGHT_FLOOR_HELD` event (with `hold_kind=preflight_floor`) until this generation's `explore` **AND** `critic` have each reached terminal `COMPLETE`. This is terminal completion only: the floor never invents a critic pass/fail verdict, and the claim releases only when **both** the preflight and plan-review floors release, so it is one mode branch, not a second gate. The staging/claim existence check resolves "this generation" with a **title-based** coordinator predicate shared by both layers — the latest coordinator titled `Initial coordination` or `Acceptance revision`, so a within-generation helper coordinator (`Coordinator attention`, `Apply critic revalidation`, `Apply inherited research revalidation`, `Delivery policy repair`) never hijacks the anchor in either layer — evaluated **per profile** so the two layers agree: a coordinator that authored both its own preflights (the `COL-4274d1d8d9` shape) takes exactly zero staging mutations and emits no `PREFLIGHT_FLOOR_*` events, while one that authored only one of the pair has just the missing half backfilled (so an explore-only or critic-only gate-free graph is never held permanently), and because the floor is scoped to gate-free classification, a policy-required coherent collection and every pre-cutoff (non-coherent) collection keep the exact existing claim behavior. To diagnose why a `READY` implement is not starting on a gate-free collection, look for `PREFLIGHT_FLOOR_HELD` alongside `PLAN_REVIEW_FLOOR_HELD` in `praector events`.

**A failed generation gate does not release the floors on its own.** The preflight floor is a terminal-`COMPLETE`-only check and the plan-review floor requires a terminal passing verdict, so an `explore`, `critic`, or `plan_review` that ends `FAILED` keeps its floor held rather than reading a missing decision as a release. Release then happens only via the failed gate's own retry-then-coordinator-attention path, the fail-review repair lineage for a `verdict: fail` plan review (a **newer** passing review), or an explicit operator collection revision — never because a gate crashed or was rejected. If an implement appears stuck on a gate-free collection, check whether one of its generation gates is `FAILED` (a permanent `PREFLIGHT_FLOOR_HELD`) rather than merely `READY`/`RUNNING`; the durable fix is the retry/attention/repair/revision path, not a manual claim override.

**Stuck-floor liveness surfaces a permanent floor hold as one `Coordinator attention`.** A floor-predicate disagreement (for example a generation-anchor mismatch) can hold a `READY` implement forever while every other liveness mechanism — crash recovery watching `RUNNING` attempts, attempt budgets watching `FAILED` tasks — stays silent, because the graph looks consistently-but-wrongly unready. The scheduler's stuck-floor sweep escalates that: when a `READY` implement has been floor-refused (`PREFLIGHT_FLOOR_HELD` / `PLAN_REVIEW_FLOOR_HELD`) repeatedly with no graph movement, or a `BLOCKED` Collection has no nonterminal/blocking task, it creates exactly ONE non-blocking `Coordinator attention` task whose reason cites the stuck task id, the hold kind, and that no graph movement occurred. To read it: list the collection's events for `STUCK_FLOOR_ATTENTION` (deduplicated by the current material-plan fingerprint) and the `Coordinator attention` task it spawned. It is **advisory graph-shaping only** — the attention coordinator re-plans the graph; the sweep never forces a claim, relaxes a floor or the passing-review coverage rule, or fires repeatedly for the same graph state (an outstanding attention or a genuine graph change re-arms it), and it never fires on a legitimately `WAITING` prerequisite or in pre-cutoff / policy-required collections. If you see repeated `PREFLIGHT_FLOOR_HELD` labels for one implement with no progress, that is exactly the signal — inspect the generation's gate states and any `Coordinator attention` task rather than manually overriding the claim.

**A completed Collection that cannot be accepted is surfaced before delivery.** The reconcile pass only visits `RUNNING`/`BLOCKED` Collections, so a Collection that has already reached `COMPLETE` would otherwise stay silent until the operator runs `praector collection accept` and discovers an acceptance-only validator surprise — a check `collection accept` applies but the terminal-state computation does not. The scheduler's acceptance-readiness sweep is the observability twin of the stuck-floor sweep: it runs the same read-only acceptance decision predicate the accept/PR path uses over `COMPLETE` Collections and, when one would be refused, records exactly ONE deduplicated `ACCEPTANCE_READINESS_WOULD_BLOCK` event whose `reason` names the first would-block reason. To bound background cost, that predicate is evaluated per collection at most once per 30 seconds (`Scheduler.readySwept` / `acceptanceReadinessCooldown`) rather than on every 1s daemon tick — a collection newly flipped to `COMPLETE` is still observed on the flip tick, so the cooldown only delays re-reporting an already-settled collection whose graph was edited out-of-band (up to ~30s late; it never delays a first report). To read it: list the collection's events for `ACCEPTANCE_READINESS_WOULD_BLOCK` (deduplicated by the current material-plan fingerprint, so an unchanged Collection reports once and any real graph change re-arms it) — the `reason` is the same message `collection accept --dry-run` would print. Common would-block reasons: a `COMPLETE` `review`/`plan_review` with a missing or non-`pass`/`fail` `verdict`; a passing review that does not disposition its inherited directives or its review impact enumeration; a candidate disposition citing a non-durable decision; or a stale required critic seal. It is **observability only**: it never gates, blocks, pre-empts, auto-accepts, or auto-merges anything, never regresses a `COMPLETE` Collection to `BLOCKED`, never satisfies a revision, and adds no second Git fast-forward probe (the safe fast-forward decision stays the accept-time `AcceptancePlan`'s, so a git error is never mistaken for true divergence). Acceptance itself still validates at accept time exactly as before; the sweep only surfaces the same verdict earlier. This is not the same as the stuck-floor sweep, which flags a `BLOCKED`/floor-held graph that cannot move; a `COMPLETE` Collection is deliverable-graph-complete but may still be non-acceptable, and that is the gap this event closes.

**A settled `BLOCKED` Collection whose repair lineage never got its carry edge self-heals.** A `failed review -> repair -> fresh passing review` cycle normally wires its carry automatically when `Scheduler.ensureReview` runs at integration time. If the cycle settled under an older binary, or the daemon died between integration and wiring, the passing review exists but carries no `verifies` edge onto the original implementation, so the coverage rule can never be satisfied and no reachable graph movement flips the Collection — it looks reviewed-and-good while acceptance is structurally unreachable. The daemon's `BLOCKED` reconcile pass now heals this (Phase 3.6 cadence: the heal sweeps are rate-limited per Collection to one pass every 30s, and the first reconcile after a daemon (re)start always runs them, so recovery is never delayed up to the interval — a gap that appears inside a cooling window heals on the next sweep tick instead of the tick it appeared): `Scheduler.backfillRepairLineageCarryEdges` adds the missing `implement -> passing review` carry edge through the same resolver `ensureReview` uses and records one `REPAIR_LINEAGE_BACKFILLED` event per carrying review, after which the existing all-terminal + coverage recompute flips the Collection to `COMPLETE` in the same tick. To read it: list the collection's events for `REPAIR_LINEAGE_BACKFILLED` (payload names the carrying review and the backfilled implementation ids); a healthy post-fix collection emits none, and repeated ticks are byte-idempotent (the sweep pre-checks existing edges so a live collection never churns). It is a graph-edge-only repair: it never invents or alters a verdict, never lets a plain `depends_on` chain count as coverage, never touches `ImplementationsMissingPassingReview`, and adds no config knob, CLI command, or MCP surface. Because a backfill is a real graph mutation, it deliberately counts as graph movement for the stuck-floor / acceptance-readiness dedup (it is not in `stuckFloorNonMovementEvents`), so a healed Collection does not also raise a spurious stuck/acceptance marker on the next tick.

**A `COVERAGE_GAP` `BLOCKED` Collection whose passing review was coordinated-planned (depends_on-only) self-heals too.** The repair-lineage heal above anchors on a `verdict=fail` review; the shape it deliberately leaves untouched is a **passing** review a coordinator created with a plain `depends_on` onto an implementation — no failed parent, so `Scheduler.ensureReview`'s `FindRelatedReview` guard early-returns and never writes the `verifies` edge the coverage rule needs, and the Collection reconciles permanently `BLOCKED` naming `COVERAGE_GAP` with the offending implementation id. The daemon's `BLOCKED` reconcile pass now also runs `Scheduler.backfillPlannedReviewCarryEdges` (immediately before the stuck-floor escalation, gated to a **coherent** collection whose current blocked reason is `COVERAGE_GAP`, and behind the same per-Collection 30s recovery-sweep cooldown so a skipped tick runs neither the heal nor the escalation attention it would otherwise suppress), which attaches the missing `implement -> review` `verifies` carry edge per `verdict=pass` depends-on review and records one `PLANNED_REVIEW_CARRIED` event per carrying review (payload names the carrying review and the carried implementation ids), then the same all-terminal + coverage recompute flips the Collection `COMPLETE` in the same tick. To read it: list the collection's events for `PLANNED_REVIEW_CARRIED`; the carries themselves are visible with `praector graph --edges`. Like the repair-lineage heal it is graph-edge-only (coverage rule and terminal cores untouched, never widens membership), is kept OUT of `stuckFloorNonMovementEvents` (real mutation), and is byte-idempotent. The prevention is upstream: a `praector task request --profile review` that depends on an implement, or a `praector task add-dependency <review> --on <implement>`, now attaches the `verifies` edge at creation, so freshly-coordinated graphs never need the sweep. If a genuinely stuck Collection keeps escalating, the collection-block escalation is **round-bounded**: after 3 completed ineffective attention rounds it stops raising `Coordinator attention` and emits a single terminal `ESCALATION_EXHAUSTED` event (once per material-plan fingerprint) instead of going silent — so an escalation that never resolves is now a loud, terminal signal rather than a permanent quiet `BLOCKED`.

For example, API-key authentication plus per-key rate limiting is classified as `implementation_change`, `security`, and `stateful_behavior`, so the minimum pre-write path is:

```text
coordinator
  -> critic
  -> plan_review
  -> implement
  -> review
  -> challenge (critical)
  -> verify (critical)
```

If the coordinator already created suitable gates, Praector reuses them. While a coordinator is still active, deterministic policy does **not** auto-create a competing `Policy plan review`; the claim-time write barrier keeps implementation unclaimable while the coordinator publishes its final blocking review. If planning terminates without a required plan review, the scheduler then creates the fallback policy review and gates pending/ready implementation tasks. A failed plan review uses the normal durable coordinator-repair loop. Inspect the computed policy with:

```bash
praector collection show COL-...
```

The JSON includes `planning_policy` with `critic_required`, `plan_review_required`, categories, and reasons. It also includes `critic_revalidation`, showing the latest critic, sealed and current material-plan fingerprints, baseline source, and `stale` state. `revision_plan_seal` identifies fresh human-revision planning; `compatibility_plan_seal` is legacy-only, and bootstrap can append a corrected provenance event for the known legacy revision-publication race when lineage is provable.

For required-critic work, the first critic is sealed when the coordinator reaches its first final plan-review handoff. If a later coordinator repair/revision changes implementation/research/advice contracts or meaningful dependencies, Praector blocks plan review and write claims, creates `Revalidate materially changed plan`, then creates `Apply critic revalidation` coordinator work. If that coordinator makes another material change, another critic round is expected. Status changes, timestamps, coordinator/reviewer bookkeeping, and orchestration-only edges do not trigger revalidation.

## Gate traceability: reading a rejected submit and clearing a legacy exception

Directive traceability is enforced deterministically at three points: the reviewer's `praector result submit`, the claim-time planning barrier, and collection acceptance. Sibling-effect (impact) enumeration is enforced at exactly two points: the reviewer's `praector result submit` and collection acceptance — there is no claim-time impact-enumeration gate. No CLI command, flag, or output is involved.

A rejected review/plan-review submit names exactly what is missing, deterministically:

- `directive_dispositions did not disposition directive ids: T-…,T-…` — the result must add one disposition object per listed stable directive id (`<source-task-id>:<kind>:<ordinal>`), each with `disposition` (`satisfied`/`deferred`/`explicit_exception`) and concrete `evidence`. Rerun guidance: the reviewer simply resubmits with the dispositions; the ids come verbatim from the Envelope's `inherited_directives`.
- `directive_dispositions <id> deferred requires a durable decision_id` — record the decision first (`praector decision add --statement ... --collection COL-...`) and resubmit citing it.
- `directive_dispositions <id> is a MUST-level directive and cannot be deferred` — a directive whose level is MUST (structured `normative_level` or a leading `MUST:`/`MUST NOT:` prefix) must be resubmitted as `satisfied`, or as `explicit_exception` with a durable decision id; deferral is reserved for SHOULD-level and unlevelled directives.
- `requires citable evidence (a file path, a test name, or a command)` — the disposition or impact-site evidence is generic prose ("verified in code", "n/a"). Cite something a human can open: a path such as `internal/praector/policy.go`, a test name such as `TestDirectiveTraceabilityRejectsMissingDispositionsThenAcceptsCompleteSet`, or a command such as `go test ./internal/praector/ -run TestDirective` / `make test-go`.
- `references unknown directive ids (report genuinely new directives under additions, not dispositions)` — move the new directive into `additions` with a `reason`.
- `passing review requires impact_enumeration …` / `impact_enumeration.sites[N] …` — the passing review must name its enumeration method and dispose every listed sibling-effect site with citable evidence; an introduced configuration knob with no `reader_paths` is reported as the blocking introduced-but-never-read defect.
- `impact_enumeration does not account for the derived configuration candidates …` — Praector derived candidate introduced knobs from the collection diff (`git diff base...integration` added lines: flag literals, environment-variable names, config/table keys, setting-like keys; git's own flags and well-known environment names are exempt). Account for each named candidate by listing it in some site's identifier/`reader_paths`, or add an `impact_enumeration.candidate_dispositions` entry: `not-introduced`, or `deliberately-unread` with a durable decision id. The self-reported `introduced_knob` flag cannot decline this rule; the derived list is heuristic and human-falsifiable, not a completeness proof. The candidate list is recomputed against the collection integration branch at each check, so a genuinely new knob appearing at acceptance is correctly required rather than treated as drift.
- `oracle-exception review requires a non-empty probes list …` — the conformance-exception result must add probes with `scenario`, `command_or_test`, and `observed_outcome`.

If a completed review's gap is only discovered later, Praector records a `DIRECTIVE_TRACEABILITY_GAP` event on that task (visible via `praector collection show` / events) instead of silently passing.

Two more auditable events make previously silent results distinguishable, and neither one blocks work — they are informational. A `CONFIG_BASIS_UNAVAILABLE` event is recorded (at most once per collection) when the diff-derived knob candidate derivation cannot proceed at all because the project root is not a Git repository or the base/integration branch is absent, naming the missing ref; this is deliberately distinct from a change that genuinely introduced no knobs, which records nothing. A `DIRECTIVE_TRACEABILITY_EMPTY_HARVEST` event is recorded (at most once per consumer, by the scheduler sweep and the acceptance check) when a completed review/plan_review has a directive-bearing critic/plan_review/advise ancestor that yields zero harvestable directives, naming the consumer and the checked source task ids; a review with no planning ancestor at all records nothing. If you see a `CONFIG_BASIS_UNAVAILABLE` event, confirm the collection's integration branch (and its base) actually exist and were integrated — an absent branch means candidate accounting did not run. If you see an `DIRECTIVE_TRACEABILITY_EMPTY_HARVEST` event, the planning ancestor completed but emitted no directives worth tracking; treat it as a prompt to check that upstream planning output, not as a failure to resolve.

Collections whose reviews completed before this contract have results without the new fields. New submissions are always strict, but the retroactive claim-time and acceptance gates honor one documented, scoped escape hatch so history is not rewritten or retroactively failed. An operator creates it with `praector decision add` against the specific collection — without `--task` (a worker session always records decisions task-scoped, and a task-scoped decision can never arm the escape) — and the statement must name the collection id:

```bash
praector decision add --collection COL-... \
  --statement "Legacy gate-traceability exception: pre-contract review results accepted as-is for COL-... <why>" \
  --rationale "<evidence>"
```

A marker decision exempts a collection only when it is collection-scoped to that collection (`collection_id` set — a project-wide decision or one scoped to a different collection does nothing), its statement names that collection id, and it carries no task scope. That trio is the deliberate operator-ownership rule: the decisions table has no actor column, so scope plus task-NULL is the schema-free discriminator, and the naming requirement means a scoped decision cannot blanket a whole project. It never waives derived-configuration-candidate accounting, and it has no effect on new submissions. A wrongly created marker is retired by superseding it — `praector decision add --collection COL-... --supersedes DEC-... --statement "Retire erroneous legacy exception for COL-..." ...` — which re-enables the gates immediately (superseded decisions are ignored everywhere). Deleting is not required and should be avoided; the retirement decision keeps the audit trail. The honest default remains letting the reviewer resubmit with real dispositions.

## Troubleshooting

### `dolt executable not found`

Praector resolves Dolt through one named lookup — the `PRAECTOR_DOLT` override,
then the bundled `$PRAECTOR_HOME/bin/dolt` (and a `bin/dolt` beside the running
executable), then `PATH` — and when none of those locate a binary it reports the
sources it attempted. Diagnose from the same shell/environment that invoked
Praector:

```bash
praector doctor                 # prints the resolved path, its source, and version
command -v dolt                 # the PATH candidate
python -c 'import shutil; print(shutil.which("dolt"))'
ls "$PRAECTOR_HOME/bin/dolt"     # the bundled candidate (release installs)
```

Fixes, in resolver precedence order:

- set `PRAECTOR_DOLT=/path/to/dolt` to point at a specific binary;
- install from a release archive, whose `bin/dolt` sidecar can be copied into
  `$PRAECTOR_HOME/bin` (the canonical release install);
- add a Dolt 2.x binary to `PATH`.

On `windows-arm64` there is no bundled Dolt (upstream ships no such asset), so
that platform relies on a `PATH` Dolt until one exists.

### Integrated verification failure

Inspect `praector collection show COL-ID`, then `praector result show T-ID`. Look for the gate's commit, required checks and receipts. The daemon stores JSON logs in `$PRAECTOR_HOME/artifacts/<task-id>/attempt-<number>/`. A named test failure can trigger implementation repair. Missing selectors, skips, build failures and setup errors fail the verification Task without spending a repair. Check the batch log and correct the selector in the next proposal or restore the daemon environment. Retry with `praector task retry T-ID --reason "Runner restored"`. A completed negative verdict instead enters bounded repair. After two automatic repairs, inspect the last findings and resolve the remaining work through the coordinator. Never hand-edit receipts. Verify that database changes include `persistence` or `atomicity` in the required checks. For writes hidden behind dynamic queries or helpers, use a mandatory QA directive during planning.

For [revision findings](VERIFICATION.md#revision-findings), use a separate `Finding:` line per issue or a numbered Markdown heading. Check each regression and any required variation, control or alternate caller. A named Go subtest or pytest parameter can supply its own receipt. Compare the failure evidence to the actual assertions. Earlier failed selectors must still run. Use the verification summary to compare fresh verifier executions with reviewed evidence. A batch can share one log across several checks. Select `isolate` in the worker result for cases requiring their own process.

### Reviewer exits without a structured verdict

A `review` or `plan_review` session may occasionally exit successfully without calling `praector result submit --stdin` with an explicit `verdict: pass|fail`. That is a reviewer protocol failure, not a substantive rejection of the implementation or plan. Praector retries the same durable review Task in a fresh Attempt while retry budget remains. Only after that budget is exhausted does the review become FAILED and coordinator attention become eligible.

If a coordinator supersedes a broken review with a replacement review, Praector preserves the original review prerequisites and the implementation `verifies` lineage. Collection reconciliation also requires every completed implementation to have a completed passing verifier before reporting the Collection as `COMPLETE`; otherwise it remains `BLOCKED`.

On upgrade, reconciliation also backfills this lineage for older collections that already contain a same-role `superseded_by` review chain, so an already-completed passing replacement reviewer can become valid acceptance evidence without rerunning the implementation.

### OpenCode exits immediately and log shows usage text

Inspect:

```bash
praector logs T-... --tail 120
opencode run --help
```

Praector uses the tested invocation style:

```text
opencode run --pure --format json --auto --agent build --dir <task-worktree> ...
```

### OpenCode returns `UnknownError: Unexpected server error` immediately

First inspect the Task log:

```bash
praector logs T-... --tail 120
```

If the log contains only an OpenCode `UnknownError` event and no model/tool activity, the failure may be in OpenCode's headless/session setup rather than in the Task prompt or model reasoning. Praector synchronizes the child process `PWD` with the assigned task worktree because some OpenCode `run` versions have resolved project/session context from both process cwd and `$PWD`.

Verify OpenCode independently from the Task worktree if needed, then retry the durable task without losing its failed Attempt history:

```bash
praector task retry T-... --reason "Transient OpenCode headless failure"
```

The original Task and all failed Attempt logs remain auditable; the retry is a new replacement Task linked by `superseded_by`.

### Worker appears to operate in the original checkout

Inspect log tool calls and Task state:

```bash
praector task show T-...
praector logs T-... --tail 120
```

The workdir should be under `$PRAECTOR_HOME/worktrees/...`.

### Worker Python resolves to the operator shell's virtualenv

Managed OpenCode runs strip an inherited active `VIRTUAL_ENV` activation before launch. The native Praector executable does not need a Python environment; the sanitization remains to stop the operator shell's environment from becoming the project runtime. If you manually enter a Task worktree from an activated shell, that shell still owns its activation.

For project tests, activate the project's own environment explicitly, for example:

```bash
./.venv/bin/python -m pytest
```

### Review is `VERIFYING`

This is normal immediately after result submission. The review becomes dependency-visible `COMPLETE` only after its process exits and Praector finishes deterministic post-processing.

### Collection complete but base branch unchanged

Expected. Completion and acceptance are separate:

```bash
praector collection accept COL-... --dry-run
praector collection accept COL-...
```

### Zombie `dolt` processes pile up beside a PID-1 daemon

When the `praector` daemon runs as container PID 1 with no init process, the count of
`Z`-state (zombie) `dolt` processes grows steadily at roughly the query rate, each with
the daemon as `PPid`, until PIDs are exhausted:

```bash
ps -eo stat,comm | awk '$1 ~ /Z/ && $2 ~ /dolt/' | wc -l   # watch it climb before/after a query loop
```

The leak is invisible because the daemon's own reaping is correct — Dolt, not Praector,
spawns the offender. Each `dolt` query may fork a detached `dolt send-metrics` telemetry
process that a reaperless PID 1 never reaps. The daemon's logs and exit codes stay clean,
so nothing points at it.

As config-independent insurance, `praector` now sets `DOLT_DISABLE_EVENT_FLUSH` in its own
environment at process startup **only if it is not already present** (presence-based, the
way Dolt reads it; an operator-set value — including an empty string — is never overwritten
or cleared). Because every child inherits the daemon's environment (see
[OpenCode process environment](#opencode-process-environment)), the suppressed fork then
applies to daemon queries, worker-launched `praector` shims, and operator one-shots alike.
This is insurance, not a replacement for a real init.

The complete deployment-side remedy is still to give the container a **real init** — for
example Compose `init: true` — so orphaned children are reaped regardless of source. Adding
`dolt config --global --add metrics.disabled true` is worth doing, but on the bundled Dolt
(2.8.x) it does **not** by itself stop the detached fork, so do not rely on it alone. The
`DOLT_DISABLE_EVENT_FLUSH` env var plus a real init are the version-stable fixes.
See issue #12.

## Development/test reset

For isolated testing, prefer a disposable `PRAECTOR_HOME`:

```bash
export PRAECTOR_HOME=/tmp/praector-test
```

A full manual destructive reset is documented in [STATE_AND_RECOVERY.md](STATE_AND_RECOVERY.md#full-local-reset-for-developmenttesting).

## OpenCode process environment

Managed OpenCode runs preserve the caller/provider environment except for an inherited active Python virtualenv activation. Parent-virtualenv sanitization is enabled by default: Praector removes `VIRTUAL_ENV`, `VIRTUAL_ENV_PROMPT`, and only that virtualenv's executable-directory entry from worker `PATH`. This prevents project worker commands such as `python` and `pip` from accidentally resolving into the operator shell's environment.

`PWD` is forced to the assigned Praector worktree, matching subprocess cwd and OpenCode `--dir`, so all three working-directory views remain consistent. Other provider/user environment variables remain available.

If a project intentionally requires the parent Python virtualenv to remain active, opt out explicitly:

```bash
PRAECTOR_SANITIZE_PARENT_VENV=0 praector daemon
```

The native executable is already runtime-neutral; no pipx/uv environment is needed for Praector itself.

Attempt logs include a small `# HARNESS` diagnostic header with the command, profile, worktree, model, prompt size/hash, inherited virtualenv path, and whether parent-venv sanitization was enabled. It does not dump the full environment or prompt.


## Planning-only completion on a change request

If a direct change Collection contains only coordinator/critic/research tasks and no implementation, current Praector marks it `BLOCKED` and may create one `Delivery policy repair` coordinator. Inspect `praector collection show COL-...` for `delivery_policy`. Direct change objectives include both imperative and conversational requests and should show `implementation_required: true`.

Workers should always have `praector` available even when parent-venv sanitization is enabled. The harness injects a dedicated control shim and exposes its path as `PRAECTOR_CLI`. If a worker reports `praector: command not found`, inspect the attempt's `# HARNESS` header for `praector_control=` and run `praector doctor` from the operator shell before retrying.


## Blocking dependency completion invariant

A task with an unresolved `depends_on` edge cannot become `COMPLETE`, even if its model submits a structured `status=complete` result after requesting blocking work. Praector defers completion to `WAITING` and records `TASK_COMPLETION_DEFERRED`; a fresh attempt is released only after all hard dependencies are `COMPLETE`. Delivery-policy repair is a terminal backstop and does not start while coordinator/explore/critic/plan-review/research/advise work remains nonterminal.

### Observing policy-gated writes

It is valid for an implementation task to appear `READY` while planning is still in progress; `READY` is durable task state, not proof that the scheduler may claim it. For objectives requiring plan review, the claim-time barrier prevents execution until the latest valid review is complete and the coordinator has terminalized. A `RUNNING implement` before those conditions is an invariant violation and should be reported.

### Dependency cycles and plan-review repair

`depends_on` is guaranteed acyclic for newly committed graph mutations. If a coordinator or internal recovery path tries to add an edge that would close a transitive cycle, Praector rejects it before commit.

For upgraded collections that already contain a coordinator/plan-review cycle, reconciliation removes the review-side coordinator prerequisite that closes the loop. If two unstarted final plan reviews exist, the older gate is superseded into the newest one and waiting coordinators/implementations are rewired to the survivor. A healthy repaired graph should therefore converge to one final plan review with evidence prerequisites, followed by implementation and independent review.


### Revalidation handoff convergence

A coordinator in `WAITING` is not an active planning prerequisite; it has already handed control to a blocking child/review. Final plan-review strengthening therefore ignores waiting coordinators. This prevents a review that already releases a coordinator from being made to wait on that same coordinator in reverse.

Coordinator-requested final review is single-flight. If a non-failed nonterminal `plan_review` already exists, a later coordinator request reuses that gate, attaches any newly required critic/research evidence, blocks the caller on it, and gates current implementations. If the review was still waiting on that active coordinator, the handoff atomically flips that prerequisite into the blocking review-to-coordinator edge. Expect `PLAN_REVIEW_REUSED` rather than a second active final-review task. Failed plan-review tasks are not reused; they follow the normal repair-and-rerun path.

### Legacy dependency-cycle migration and quarantine

`praector daemon` must remain available even when an older Collection contains a hard-dependency cycle that predates the current DAG invariant. At bootstrap and before Collection reconciliation, Praector scans for recognized legacy cycle edges. It automatically removes only the two edge shapes that are invalid by the pre-write protocol:

- `implement -> plan_review` when the review is also a prerequisite of that implementation;
- `coordinator -> plan_review` when that review already reaches back to the coordinator.

Each removal emits `LEGACY_DEPENDENCY_CYCLE_REPAIRED`. If a cycle has another shape, Praector does not infer a destructive repair. The Collection is set `BLOCKED`, emits `DEPENDENCY_CYCLE_QUARANTINED`, and is excluded from task scheduling while other Collections continue through the same daemon. The daemon prints the quarantine once per process for visibility.

## External-research capability

Project markers include:

```toml
[capabilities]
current_external_research = true
```

The default is `true`, including for legacy project rows that predate the field. Set it to `false` when the configured harness must not be trusted to retrieve current external information. A Collection that deterministically needs fresh research, or a specialist that raises `RESEARCH_REQUIRED`, is then blocked/quarantined with `RESEARCH_CAPABILITY_REQUIRED` rather than continuing from model memory. Re-run project initialization/registration after changing durable project configuration so the stored project config is refreshed.

## Opt-in browser (CDP) capability

The real-browser capability is **default off**. Enable it and point it at an operator-run Chromium exposing CDP on host loopback:

```toml
[capabilities]
browser = true

[browser]
cdp_url = "http://127.0.0.1:9222"
```

`browser` defaults to `false` (unlike `current_external_research`), including for legacy project rows and markers with no `[browser]` table, in which case `cdp_url` resolves to the blessed default `http://127.0.0.1:9222`. `cdp_url` is a top-level `[browser]` table (and a top-level `browser.cdp_url` config_json key), **not** nested under `[capabilities]`. `praector project show` and the MCP `praector_project_show` resource project both fields through the existing `config_json` passthrough; there is no separate CLI flag or MCP tool. Re-run project registration after changing durable project configuration so the stored config is refreshed.

When enabled, the capability grants browser access to the `research` and `implement` profiles **only**, decided by the single named `BrowserProfiles` predicate and applied at every decision site together. A granted attempt receives `PRAECTOR_CDP_URL=<cdp_url>` and `PRAECTOR_ARTIFACT_DIR=~/.praector/artifacts/<task>/attempt-<n>` (created outside any worktree so evidence never trips the read-only Git-mutation check), and an optional `chrome-devtools-mcp` entry is added to its inline config when `npx` resolves (degrading silently to env-var-only otherwise). Every other profile — `coordinator`, `explore`, `critic`, `plan_review`, `review`, and `advise` — stays byte-identical to a capability-off run and has both variables stripped even if the parent/daemon environment leaked one. Every attempt's HARNESS log header records the durable audit field `browser_cdp=<url|off>`, derived from the scheduler's grant decision and never from the environment.

Blessed operator browser (a container exposing CDP on host loopback only; Praector manages no container, health probe, lease, or process):

```bash
docker run -d --rm -p 127.0.0.1:9222:9222 chromedp/headless-shell
```

(Add `--shm-size 2G` for memory-heavy pages. Never use the interface-wide `-p 9222:9222` form, which publishes the port on every interface. If you instead point `cdp_url` at a host-side Chrome, launch it with an explicit `--user-data-dir`.)

**Threat model:** Chrome DevTools Protocol is **unauthenticated**. This capability is drift-proofing for models (a live browser to observe and probe), **not** a security boundary or isolation against a compromised host, and the DevTools origin policy is never authentication. The operator browser is shared: a granted attempt creates its own CDP target and must not assume exclusive control. `cdp_url` is trusted operator configuration that Praector never probes or validates, so keep it pinned to host loopback.
