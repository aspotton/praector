# Praector MCP tool and resource catalog

This catalog reflects the commandHelp-driven MCP surface. The live tool schema is authoritative for the installed daemon. Pass JSON booleans/arrays as native values, and use exact durable IDs.

Privileged tools are advertised only when `[mcp] privileged = true` or `PRAECTOR_MCP_PRIVILEGED=1` on an already-enabled listener.

## Top-level tools

- `praector_init({root_path, name?, base_branch?, opencode?})` — **privileged, real write**. Registers the Git repository at an absolute `root_path`, writes its project marker, and never uses daemon cwd.
- `praector_run({objective, project, title?})` — queues a new Collection and coordinator against explicit `PRJ-*`; daemon executes it asynchronously.
- `praector_status({target?, project?})` — status for explicit Project context or a `COL-*`/`T-*` target. Provide at least one context value.
- `praector_graph({collection?, project?})` — current durable graph for explicit Collection or Project context.
- `praector_doctor({project})` — dependency and registration checks for explicit Project.
- `praector_logs({target})` — Attempt log metadata for a `T-*` or `COL-*`; use the operator CLI for streamed `--tail` output when MCP metadata is insufficient.

## Collection tools

- `praector_collection_show({collection})` — full Collection JSON: Tasks, policy, critic freshness, revisions, PR/acceptance history.
- `praector_collection_revise({collection, reason})` — queues mandatory repair for a `COMPLETE`, unaccepted Collection; creates a revision and coordinator.
- `praector_collection_diff({collection, target?, stat?})` — Git diff against the Project base branch or explicit target.
- `praector_collection_pr({collection, base?, title?, remote?, draft?})` — **privileged, plan-only**. Validates and returns deterministic PR plan/copy and **persists a durable `pr_plans` row, returning its `plan_id`**; does not push or create/update a remote PR.
- `praector_collection_pr_deliver({plan_id, reason?, open?})` — **privileged, real push/PR**. Consumes the saved plan exactly once, re-validates (collection COMPLETE + independent review PASS on the plan head SHA), pushes the plan-pinned branch, and creates/reuses the PR. Never merges and never deletes a remote branch; every pointer comes from the stored plan, not the caller.
- `praector_collection_accept({collection, target?})` — **privileged, plan-only**. Validates and returns fast-forward/already-contained/diverged acceptance plan; does not merge or record acceptance.
- `praector_collection_cleanup({collection, delete_branches?, force?})` — **privileged, real destructive write**. Removes managed worktrees; collection branches deleted only when accepted or explicitly discarded, task branches freely cleanable. `force` permits pre-acceptance worktree cleanup only (never collection-branch deletion).

## Project and profile tools

- `praector_project_list({})` — lists registered Projects; preferred first call when Project ID is unknown.
- `praector_project_show({project})` — Project configuration for explicit `PRJ-*`.
- `praector_profile_list({})` — built-in profiles and capability modes.
- `praector_profile_show({profile})` — inherited global contract plus one role contract. Valid profiles: `coordinator`, `explore`, `critic`, `plan_review`, `research`, `implement`, `review`, `advise`.

## Task and graph tools

- `praector_task_show({task})` — Task JSON with dependencies/dependents and result.
- `praector_task_list({collection?, project?})` — Tasks for explicit Collection or Project context.
- `praector_task_retry({task, reason?})` — queues a replacement for terminal `FAILED` Task; preserves/supersedes old history and rewires dependents.
- `praector_task_request({caller, profile, title, objective, reason, blocking?, depends_on?, workspace?})` — creates or deduplicates durable delegated work. `depends_on` is an array of existing same-Collection Task IDs. `workspace` is normally `auto`, otherwise `inherit`, `collection`, or `isolated` when semantics require it.
- `praector_task_add_dependency({task, on, caller?})` — coordinator-only hard edge mutation. `task` becomes dependent on prerequisite `on`; cycle and scope guards apply.
- `praector_task_supersede({old, with, reason?, caller?})` — coordinator-only replacement/rewire. Preserve a concrete reason and coordinator caller.
- `praector_context_show({task?})` — compiled durable context for a Task. External MCP callers should always pass `task`.
- `praector_coordinator_attention({reason, task?, blocking?})` — requests graph-level coordinator work. Pass the calling Task when outside managed worker environment.

## Result tools

- `praector_result_show({task?})` — structured durable Task result. External MCP callers should pass `task`.
- `praector_result_submit({result, task?, status?, summary?})` — submits a structured result and moves the Task to verification. External MCP callers should pass `task`. Review and plan-review results require `result.verdict` of `pass` or `fail`.

Example implementation result payload:

```json
{
  "task": "T-...",
  "result": {
    "status": "complete",
    "summary": "Implemented and verified the bounded change",
    "pr_summary": "Adds the requested behavior with regression coverage.",
    "changes": ["Added the behavior", "Added regression tests"],
    "evidence": ["go test ./..."],
    "risks": [],
    "unresolved": []
  }
}
```

## Memory and decision tools

- `praector_memory_add({text, project?, collection?, task?, scope?, state?, kind?})` — adds durable memory. Supply explicit context. Defaults are normally collection scope, candidate state, finding kind.
- `praector_memory_list({project, collection?, state?})` — lists memory for explicit Project and optional Collection. The live schema currently requires `project`; pass it even when a Collection is known. Default state is accepted.
- `praector_decision_add({statement, rationale?, project?, collection?, task?})` — adds a durable decision. Supply explicit context rather than relying on daemon cwd.

## MCP resources

Resources expose namespaces/launch-only help and JSON listings:

| URI | Contents | MIME type |
| --- | --- | --- |
| `praector://projects` | Registered Project listing | `application/json` |
| `praector://profiles` | Built-in profile listing | `application/json` |
| `praector://help/daemon` | Daemon help; daemon itself is launch-only | `text/plain` |
| `praector://help/collection` | Collection command help | `text/plain` |
| `praector://help/task` | Task command help | `text/plain` |
| `praector://help/context` | Context command help | `text/plain` |
| `praector://help/coordinator` | Coordinator command help | `text/plain` |
| `praector://help/result` | Result command help | `text/plain` |
| `praector://help/memory` | Memory command help | `text/plain` |
| `praector://help/decision` | Decision command help | `text/plain` |

## Semantic cautions

- A successful queue-write confirms durable creation, not completion.
- A tool-domain failure is returned as an MCP tool error; do not treat client transport success as domain success without reading the result.
- `collection pr` and `collection accept` are plan-only on both surfaces; the push/PR side effect is a separate, explicit verb — the `collection pr deliver` / `praector_collection_pr_deliver` tool (or the CLI `collection pr deliver PLAN_ID`) — and `collection accept` on the CLI can fast-forward/record. Delivery re-validates against the collection named in the plan row, so a stored plan's gate verdicts are informational only.
- `collection pr deliver`, `collection cleanup`, and `init` are deliberately real writes, so authorization must be checked immediately before calling them.

## Server-initiated event stream

Beyond the tool and resource surfaces, an **already-running** daemon with MCP enabled also serves an observation-only SSE stream at `GET /mcp` (targets MCP **2025-06-18** in version scope, not conformance). This is not a callable tool — it is a stream the transport opens after the same loopback-authority and `MCP-Protocol-Version` gates a POST passes. A subscriber narrows what it receives with four connect-time query parameters — `project=PRJ-*`, `collection=COL-*`, `type=EVENT_TYPE`, `level=LEVEL` — that apply both to live delivery and to `Last-Event-ID` reconnect replay; none is authorization, they are delivery filters only, because loopback is the security boundary (or, under the default-off `allow_external` non-loopback opt-in, its reduced CSRF/DNS-rebinding-shaped Origin check — never authorization). The default effective level is `info`, and any event type not explicitly listed in the fixed mapping is `debug` and therefore muted by default (subscribe with `level=debug` to see it). The JSON-RPC `logging/setLevel` method is an **all-streams broadcast** (exact for one observer, last-writer-wins across many), not per-connection, because the protocol layer carries no session identity today. When no daemon is running or when the caller is a short-lived worker session, prefer the store-read equivalent — `praector events [TARGET] [--since CURSOR]` — over opening a stream. See [Operations § Server-initiated event stream](../../../../docs/OPERATIONS.md#server-initiated-event-stream-sse) for the full contract, including the frame shape (`notifications/message`, `logger: "praector"`, data keys `{event_type, event_id, project_id, collection, task, attempt, created_at}`) and the refusal set (405 non-advertising GET, 403 foreign/opaque Origin, 400 missing/wrong `MCP-Protocol-Version`, 503 concurrent-stream cap or hub-closed-during-shutdown).
- Tool coverage follows the CLI command registry, but output/side-effect semantics can differ at privileged external boundaries.

## Verification through existing tools

Use `praector_collection_show` to see the verification summary and the current gate Task ID. Inspect its result for scheduler receipts. A basic decision runs no extra tests. Do not request challenge or verify roles. The same delivery checks apply through MCP and CLI.
