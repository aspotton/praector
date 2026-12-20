# AGENTS.md — guide for coding agents working on Praector

This file is the **repository entry point for AI/coding agents modifying Praector itself**. It is not the runtime prompt for Praector worker profiles. Runtime worker behavior is documented in [`docs/AGENT_PROTOCOL.md`](docs/AGENT_PROTOCOL.md).

## Read this first

Before making architectural or behavioral changes, read:

1. [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — system boundaries and invariants;
2. [`docs/DEVELOPMENT.md`](docs/DEVELOPMENT.md) — repository layout and change workflow;
3. the focused document for the subsystem you are changing:
   - runtime profile roles/prompts: [`docs/PROFILES.md`](docs/PROFILES.md)
   - agent/delegation semantics: [`docs/AGENT_PROTOCOL.md`](docs/AGENT_PROTOCOL.md)
   - CLI: [`docs/CLI.md`](docs/CLI.md)
   - Git/worktrees/acceptance: [`docs/WORKSPACES.md`](docs/WORKSPACES.md)
   - Dolt/state/recovery: [`docs/STATE_AND_RECOVERY.md`](docs/STATE_AND_RECOVERY.md)
   - operator-facing behavior: [`docs/OPERATIONS.md`](docs/OPERATIONS.md)
   - performance/query cost: [`docs/PERFORMANCE.md`](docs/PERFORMANCE.md)

The documentation index is [`docs/README.md`](docs/README.md).

## Repository skill

Use the repo-local [`$praector`](.agents/skills/praector/SKILL.md) skill whenever a request operates, inspects, or explains the live Praector control plane through the `praector` binary or its MCP surface: Projects, Collections, Tasks, graphs, status, results, logs, revisions, retries, delivery/acceptance plans, or cleanup. Do not load it merely because a task edits Praector's source code; ordinary repository development continues to follow this file and the focused docs above.

## Central invariant

> **Agents request durable work; they never own child-agent process lifecycle.**

Do not reintroduce in-session/background-agent orchestration as the source of truth.

## Architectural invariants

Preserve these unless the change explicitly redesigns them and updates the architecture docs/tests:

- `Project -> Collection -> Task -> Attempt -> Session` are distinct durable concepts.
- **Task != Attempt != Session.** Session continuity is never required for correctness.
- The scheduler owns process lifecycle, retries, dependency readiness, recovery, and integration. Hard `depends_on` edges are an acyclic DAG invariant; never bypass the store cycle guard. Upgraded legacy cycles must be normalized before reconciliation, and unknown cycle shapes are quarantined to their Collection rather than guessed at or allowed to terminate the global daemon.
- OpenCode is a harness adapter, not the orchestration database or scheduler.
- The optional MCP surface is another adapter over the same `Service`/Store paths as the CLI: it is disabled by default, binds **loopback only by default** (a non-loopback bind is possible **only** via the explicit, default-off `[mcp] allow_external` / `PRAECTOR_MCP_ALLOW_EXTERNAL` opt-in AND a genuinely non-loopback addr AND a configured shared bearer token (`[mcp] token` / `PRAECTOR_MCP_TOKEN`, env wins), which relaxes just the authority gate to a DNS-rebinding/CSRF-shaped Origin check — accepting no-Origin, rejecting a literal `null` Origin and an Origin/Host port mismatch — with a loud startup WARNING, while a flag-on + loopback addr stays byte-identical to the strict path; a tokenless non-loopback bind **refuses to start** at bind time (a fail-closed floor, error naming `PRAECTOR_MCP_TOKEN` never its value), and a configured token gates **every** request (`tools/call`, `tools/list`, resources and the SSE `GET` alike) at the single pre-dispatch gate above the method switch with a constant-time (`crypto/subtle`, header-only `Authorization: Bearer`, RFC 6750 `WWW-Authenticate: Bearer` on 401) check, in one deterministic order origin 403 -> token 401 -> version 400 -> dispatch identical for loopback/foreign and GET/POST (`/health` is a separate ungated info-free mux path); the token is **transport authentication only** — it proves the caller holds the shared secret and is never MCP OAuth 2.1 conformance and never authorization (it grants no bypass of the review/acceptance/privileged gates), and when unset a loopback bind adds no authentication and is byte-identical to the pre-token transport), and is enqueue-only — it never constructs a scheduler, launches processes, runs a collection, or bypasses policy/review/acceptance. Its tool/resource surface is commandHelp-driven, giving **command/surface coverage parity** (each CLI command maps to exactly one tool/resource via `serviceOps`, so the surfaces cannot drift) rather than a claim of unrestricted behavioral parity; read-only and pass-through queue-write tools reuse the identical gated `Store` methods, and the privileged write tools (`collection pr`/`accept`, which only validate/plan and never push/merge/accept; `collection pr deliver`, which performs the real branch push + PR create/update from a stored `pr_plans` row via push + FindForHead-first create/update only — never a merge verb and never a remote-branch deletion, re-validating the Collection named in the plan row and consuming the plan exactly once through a guarded UPDATE under the store lock; `collection cleanup`, which performs real worktree/branch removal; plus explicit-root project `init`/registration) sit behind a separate, default-off `privileged` opt-in. It advertises only the single MCP protocol revision it implements and meets any other well-formed requested revision with a counter-offer advertising the implemented revision (never echoes an unsupported one; Invalid-params is reserved for a missing/empty/non-string/malformed version, the missing/empty edge being a documented fail-closed hardening), requires a matching `MCP-Protocol-Version` header on post-`initialize` requests, validates each request's Host/Origin as a loopback authority before dispatch (rejecting a foreign, literal `null`, or otherwise-opaque Origin; DNS-rebinding defense on top of the socket-bind gate; in `allow_external` foreign mode a reduced CSRF-shaped check still rejects a literal `null` Origin and an Origin/Host port mismatch while accepting a no-Origin request, and the protocol-header gate stays enforced for foreign clients — this reduced check is CSRF/DNS-rebinding defense, never authorization), carries no implicit daemon cwd (project inference requires an explicit `PRJ-*`/`COL-*`/`T-*` id, and a collection-only context resolves its owning project via a fail-closed store-backed resolver), and requires an absolute `init` `root_path`; `collection cleanup`/`init` are described as performing real removal/registration (not plan-only), and resources advertise accurate content types. The push surface targets MCP **2025-06-18** explicitly (the current 2026-07-28 revision differs; its subscriptions/listen + MRTR model is deferred roadmap, not current conformance): a `GET /mcp` advertising `Accept: text/event-stream` opens an **observation-only** SSE stream carrying only `notifications/message` logging frames and **never a JSON-RPC response** (a non-advertising `GET` still gets 405 and the POST surface stays byte-for-byte unchanged); the stream is **loopback-gated identically to POST** (the shared authority gate runs above method dispatch and the `MCP-Protocol-Version` gate refuses any un-negotiated `GET` before any byte — a missing header as the spec's 405 no-stream answer so pre-negotiation SDK clients still connect over POST, a wrong revision as the same 400 POST enforces), fan-out is **non-blocking** on the write path via a bounded side-channel drained outside the Dolt file lock (a stalled client at most drops and closes its own stream, never stalling `Store.Event()`), and **all stream/level/replay state lives in the Praector wiring layer, never inside the domain-agnostic `internal/praector/mcp` package** (DEC-17fa4b4aff).
- Project file state belongs in **Git**; organizational/orchestration state belongs in **Dolt**.
- Workers execute in Praector-managed worktrees, never by mutating the user's original checkout.
- `coordinator`, `explore`, `critic`, `plan_review`, `research`, `review`, and `advise` are read-only with deterministic Git mutation checks.
- Every read-only worker must treat no-net-workspace-mutation as part of completion: capture its starting Git status, prefer verification modes that avoid incidental repository writes, restore only artifacts/changes caused by its own checks, and verify the final status matches the starting baseline. Never erase pre-existing or candidate state merely to make the worktree clean.
- Only `implement` owns project-file mutation in the current release.
- Real-browser (CDP) access is a default-off project capability (`[capabilities] browser` + `[browser] cdp_url`, both defaulting off / the blessed loopback constant) granted to `research` and `implement` attempts **only**, decided by the single named `BrowserProfiles` predicate and consulted at all three sites (scheduler env injection, HARNESS header `browser_cdp`, inline chrome-devtools config) so a grant can never appear in one but not the other. The audit header derives from that scheduler-computed grant, never from a read-back of `PRAECTOR_CDP_URL`, and a non-granted attempt has both `PRAECTOR_CDP_URL` and `PRAECTOR_ARTIFACT_DIR` stripped even if the parent leaked one. Per-attempt evidence artifacts go to `~/.praector/artifacts/<task>/attempt-<n>` (outside any worktree) so the read-only Git-mutation check stays green. CDP is unauthenticated drift-proofing for models, never a security boundary; Praector adds no CDP client, no container/health/lease lifecycle, and never probes or validates `cdp_url`. The env-conditional browser-evidence prompt contracts additionally require a motion/animation claim to be backed by a tick-stepped frame sequence spanning at least one animation cycle plus a per-tick state-trace artifact via the page's own probe hook (a single frame proves placement, never motion), with `review` flagging a single-frame motion claim as a finding through a browser-free artifact-shape check gated on the implementation's own browser access and motion claim; this is prompt prose only — Praector adds no motion classifier, no frame-step capability, and no vision-model predicate (the `[models]` vision-mapping note in `docs/PROFILES.md` is documentation guidance, not an enforced predicate).
- Native OpenCode `task`/subagent delegation remains disabled for managed runs.
- Workers request new durable tasks through Praector; they do not spawn processes directly.
- A blocking delegation ends the current attempt and later resumes the same durable Task in a fresh attempt/session.
- Every completed implementation needs independent passing review before acceptance.
- A silent implement completion is never trusted by commit evidence: an implement attempt that exits 0 with no structured result and zero new commits versus its durable `base_commit` (a `git rev-list --count base..HEAD` commit-reachability probe, never a working-tree diff or the Checkpoint-overwritten `current_head`) is an execution/protocol failure, not a completion — it returns to READY within the attempt budget and fails (with a final-text tail and coordinator attention) on exhaustion, and its candidate worktree is reset to base plus `git clean -fd` so leftovers cannot leak. A structured completion is exempt even at zero commits (semantic review catches dishonest ones, not this mechanical floor); every legitimate fallback-text auto-complete for any profile is durably marked `result_json.fallback_text_result=true` and emits a `RESULT_FALLBACK_TEXT` audit event so reviews and traceability can distrust transcript-style results mechanically.
- Completed reviews require an explicit `verdict: pass|fail`. A read-only capability violation or missing reviewer verdict is an execution/protocol failure, not a semantic rejection: retry the same durable Task within its attempt budget before any graph-level repair or coordinator escalation.
- The daemon tick has one read-path discipline and one cadence split, both mechanical (Phase 3.6, docs/PERFORMANCE.md). `Scheduler.reconcileCollection`'s tick-tail terminal recompute must go through ONE batched snapshot (`Store.reconcileCollectionBatched` feeding the shared `reconcileCollectionSnapshot` core) and never call the per-query `Store.UpdateCollectionTerminalState` wrapper; the batched form is tick-local, so the CLI/acceptance/`collection show` callers keep the byte-intact per-query wrappers and the shared decision cores are adopted, never forked (`reconcileCollectionSnapshot` gained only error plumbing, and `RefreshWaitingTasks`' three release points stay unbatched because later same-tick stages legitimately observe earlier writes). The three cold recovery sweeps (`backfillPlannedReviewCarryEdges`, `observeStuckFloors` both twins, `backfillRepairLineageCarryEdges`) share exactly ONE per-collection cooldown gate, `Scheduler.recoverySweepDue`/`recoverySweepCooldown` (30s internal constant, `readySwept` semantics including nil-map/absent-entry fall-through so the first reconcile after a (re)start always sweeps), placed at that call site as one all-or-none block preserving heal-before-twin order — never a gate inside a sweep body, never a per-sweep gate, and never a new config knob. Readiness, staging, reconciliation and the terminal recompute stay per-tick; the only accepted delta is heal latency up to one interval, and a skipped-heal tick must raise no escalation attention (the twins are in the same block). Pinned by `internal/praector/reconcile_tick_batch_test.go`.
- Deterministic planning policy is a safety floor: implementation receives repository exploration and critic preflight; freshness-sensitive external work also receives fresh research before critique; non-trivial/higher-risk work requires `plan_review`; mandatory gates may not be waived by coordinator preference. The final `plan_review` claim gate is additionally an artifact invariant of the graph, not only a `planning_policy` boolean: in a coherent Collection an implement is never claimable until its latest `plan_review` reaches a terminal passing decision (`verdict: pass`), independent of what the objective-text classifier inferred, and the missing final review is auto-staged for write-bearing collections even when every gate classified false. The exploration/critic preflight is a matching artifact floor for the same gate-free coherent mode branch: for a coherent write-bearing collection whose four gates all classified false, the scheduler stages the canonical explore + critic (parented to the generation coordinator, the review taking the critic as a prerequisite, emitting `PREFLIGHT_FLOOR_STAGED`), and the store holds the implement (`PREFLIGHT_FLOOR_HELD`) until this generation's explore AND critic each reach terminal `COMPLETE` (terminal completion only — no critic verdict is invented), releasing only alongside the plan-review floor. A coordinator that authored both its own preflights takes zero staging mutations, while one that authored only one of the pair has just the missing half backfilled (staging existence is per-profile, matching the claim floor); the generation anchor is a shared title-based predicate (the latest `Initial coordination`/`Acceptance revision` coordinator, so a within-generation `Coordinator attention`/revalidation/delivery-repair helper never hijacks it in either layer); a `FAILED` generation gate does not self-release the floors, only its retry-then-coordinator-attention path, the fail-review repair lineage, or an operator collection revision does; pre-cutoff collections stay byte-identical.
- Role-identity predicates must resolve through their single named helper, not a new inline "latest/active/generation" query. The generation-creating coordinator titles (`Initial coordination`, `Acceptance revision`) are defined once as `generationCoordinatorTitles`, consumed by the store claim floor via `generationCoordinatorTitlePredicate` (SQL) and by the scheduler staging floor / stricter `selectGenerationCoordinator` via `isGenerationCoordinatorTitle` (Go); each site keeps its own status conditions and `selectGenerationCoordinator` stays a deliberately stricter variant, so a role-identity predicate cannot silently drift from the artifact floors it gates. The non-blocking `Coordinator attention` title is likewise a single named source (`coordinatorAttentionTitle` + `isCoordinatorAttentionTask`, DISTINCT from `generationCoordinatorTitles` — an attention is a within-generation helper, not a generation), consumed by `Store.RequestCoordinatorAttention`, the stuck-floor outstanding guard, and the new collection-block escalation round counter so none can drift or add an inline title query. The scheduler additionally runs a stuck-floor liveness sweep (`Scheduler.observeStuckFloors`): a READY implement repeatedly floor-refused with no graph movement (checked via `ListEvents` on the last floor-held event's `(created_at,id)` cursor, excluding the scheduler's own floor/attention/escalation-exhausted labels) or a BLOCKED Collection with no nonterminal/blocking task raises exactly ONE deduplicated non-blocking `Coordinator attention` past an internal constant threshold — keyed to the material-plan fingerprint, advisory graph-shaping only, never a floor/coverage relaxation or a config knob. The collection-block twin is additionally **round-bounded**: because a completed attention never moves the fingerprint, its dedup folds in the COMPLETED-attention escalation round, re-arming exactly once per ineffective round and capping total collection-block escalations at 3, after which it raises no further attention and emits one terminal `ESCALATION_EXHAUSTED` (once per fingerprint); the per-task twin keeps fingerprint-only matching, and the twin now stays pure detection (does not escalate) when the cores project no holding predicate. That attention, and terminal-BLOCKED reporting in `status`/`collection show`, is annotated by ONE shared `collectionBlockedReason` helper that projects the mechanical holding predicate (`COVERAGE_GAP` with the offending implement ids, `OPEN_REVISIONS`, `CRITIC_STALE`, `DELIVERY_POLICY`) over the same decision cores as `terminalStateForCollection` — no speculative "may be a floor-predicate bug" string and no second predicate implementation may ever appear (pinned by test). The same reconcile pass also runs a repair-lineage carry-edge backfill sweep (`Scheduler.backfillRepairLineageCarryEdges`) that adds only missing `implement -> passing review` carry edges for failed-review repair lineages (reusing `ensureReview`'s resolver, one `REPAIR_LINEAGE_BACKFILLED` event per healed carrying review, byte-idempotent, coverage-rule zero-diff) so a settled `BLOCKED` collection self-heals to `COMPLETE`; its carrying-review discovery covers both the direct shape (a passing review that `depends_on` the failed review, exactly what `ensureReview` wires at trigger time) and the lineage shape (a passing review verifying a repair that is a dependents-of-the-failed-review, supersede-normalized through a bounded transitive `superseded_by` walk) — a genuine lineage-reachability membership test, never a widening to arbitrary passing reviews whose prerequisites happen to include implements. That reconcile pass also runs a **disjoint** second carry sweep (`Scheduler.backfillPlannedReviewCarryEdges`) for the shape the repair-lineage sweep deliberately leaves unhealed — a **passing** coordinator-planned review linked to its implement by nothing but a plain `depends_on` (no failed parent, so `ensureReview` wrote no `verifies` edge): for a coherent collection whose blocked reason currently names `COVERAGE_GAP` it attaches the missing `implement -> review` `verifies` carry edge (one edge per implement, one `PLANNED_REVIEW_CARRIED` event per carrying review, strict `ListEdges` pre-check, byte-idempotent, coverage-rule zero-diff), running BEFORE escalation so a healable gap self-resolves to `COMPLETE` in the same tick. Its prevention is upstream: a coordinator-created `--profile review` task or an `add-dependency` review↔implement pair attaches the verifies edge atomically at creation (`Store.RequestTask` default-off `AttachReviewVerifies` + `Store.AddDependency`), leaving direct-`CreateTask` fixtures byte-identical. Neither sweep widens the coverage rule nor touches the terminal cores; verifies edges bypass the `depends_on` cycle guard by relation only.
- Scheduler integration and failure plumbing keep three further mechanical invariants: an implement integration that fails with a git merge CONFLICT gets EXACTLY ONE automatic re-integration against a re-read integration HEAD, gated by a working-tree-free `git merge-tree --write-tree` probe whose process exit code is the sole conflict predicate (`INTEGRATION_RETRY` event; no rebase, cherry-pick, side-pick, or branch mutation ever — a persistent conflict keeps the FAILED-with-detail path); one root failure raises exactly ONE non-blocking `Coordinator attention` via a per-attempt latch shared by the integration-failed and generic task-failed sites (blocking attention is untouched); and `max_task_depth` is enforced ONLY at the two request seams (`Store.RequestTask`, `Store.RequestCoordinatorAttention`) through one shared `requestSeamTaskDepth` definition, with scheduler-staged planning scaffolding (policy/revalidation critic, apply-coordinator, policy `plan_review`, delivery repair) deliberately excluded via explicit `Depth` so a late legitimate repair stays creatable — no config knobs for any of the three.
- A `depends_on` edge must never point at a **SUPERSEDED** task, because `Store.RunnableTasks` requires every dependency `COMPLETE` exactly and such an edge silently starves dispatch (live incident `COL-32a11c4bb9`). Superseded-successor resolution funnels through ONE store-level helper (`currentSupersededEndpoints`, bounded/cycle-safe/deterministic), consumed by the two ordering-substitution seams (`Store.CreateTask`, `Store.AddDependency`) and the extended self-heal core (`repairSupersededReviewLineageFromRows`). On a truncated chain or a substitution-induced cycle the acyclicity guard is NEVER bypassed — the original dependency is retained and a `DEPENDENCY_CYCLE_REJECTED` audit event names it — and the sweep is add-then-delete, per-edge cycle-resilient, deterministic-ordered, and byte-idempotent. `Scheduler.supersededCurrentImplements` and `Scheduler.escalationHatchCallerSet` are deliberately separate, purpose-specific `superseded_by` walks, NOT ordering-substitution consumers, and must not be folded into that helper; a new `superseded_by` walk or an inline chain resolve at either creation seam is forbidden. The `Store.RunnableTasks` predicate itself must NOT be relaxed to tolerate `SUPERSEDED` deps; `Scheduler.observeStuckFloors` gains a fingerprint-deduped starvation rule (inside the one `recoverySweepDue` block, no new counter/knob) as the loud backstop for any residual strict-vs-lenient disagreement.
- `COMPLETE` does not mean merged to the base branch. Pull-request delivery and direct acceptance are explicit, separate, and audited. Pull-request delivery is a **plan/execute handshake**: `collection pr` (and the MCP `collection_pr` tool) persists a durable `pr_plans` row pinning every delivery pointer (Collection id, head SHA, base, remote, source branch, title/body, draft, informational gate verdicts) and returns a `plan_id`; `collection pr deliver` / `praector_collection_pr_deliver` is the sole execute path and accepts **only** that `plan_id` plus a free-text reason — base/remote/branch/ref-range/Collection id come from the stored row (zero caller pointers), delivery targets the Collection **named in the plan row**, the "review `PASS` on the same head SHA" predicate is defined once as a named helper reused by both plan and deliver, the plan is consumed exactly once via a guarded `UPDATE ... WHERE consumed_at IS NULL` under the store lock, PR creation is FindForHead-first so retries update instead of duplicating, a `COLLECTION_PR_DELIVERED` event carries `plan_id`+head+URL+reason, and delivery invokes only push + create/update (never merge, never remote-branch deletion). For cleanup, **task branches stay freely cleanable** while the **Collection integration branch** is deleted only under an acceptance record **or** an explicit discard represented as a live collection-scoped `decisions` row (a non-status durable record — never a new Collection status); `--force` remains a worktree-only bypass.
- External PRs use the Collection integration branch as the head; never publish an individual Task branch as the Collection PR boundary.
- Safe acceptance is fast-forward-only by default.

## Repository map

```text
README.md                    human entry point
ROADMAP.md                   prioritized hardening/MCP/escalation direction
CHANGELOG.md                 release history and per-change log
AGENTS.md                    coding-agent entry point
.agents/skills/praector/     repo-local skill for operating Praector through the CLI or MCP
docs/README.md               documentation index
docs/ARCHITECTURE.md         authoritative design overview
docs/PROFILES.md            runtime role map and built-in prompt contracts
docs/AGENT_PROTOCOL.md       runtime agent/task protocol
docs/CLI.md                  command reference
docs/WORKSPACES.md           Git/worktree/integration/acceptance
docs/STATE_AND_RECOVERY.md   Dolt/state machines/recovery
docs/OPERATIONS.md           install/run/operate/troubleshoot
docs/DEVELOPMENT.md          code layout/change guidance
docs/PERFORMANCE.md          performance baselines and query-cost optimization tracker
cmd/praector/main.go              native executable entry point
internal/praector/cli.go          CLI parser and operator commands
internal/praector/service.go        shared typed domain service layer (CLI/MCP parity seam)
 internal/praector/store.go        Dolt persistence and graph operations
 internal/praector/store_status_snapshot.go  batched status read + shared terminal-decision cores
 internal/praector/scheduler.go    deterministic scheduler/executor/recovery
internal/praector/policy.go       deterministic pre-write risk/gate classifier
internal/praector/mcp_server.go   MCP tool/resource bridge over the shared service layer
internal/praector/mcp_sse.go      SSE stream registry/level/replay wiring (stream state kept out of the mcp core)
internal/praector/mcp/            dependency-light stdlib MCP core + loopback transport
internal/praector/envelope.go     Task Envelope/context compiler
internal/praector/pull_request.go external PR provider + deterministic PR copy
internal/praector/workspace.go    Git workspace/integration/acceptance
internal/praector/harness.go      OpenCode harness adapter
internal/praector/lock_*.go       OS-specific store/scheduler locking
internal/praector/process_*.go    OS-specific worker process-tree control
internal/assets/schema.sql    embedded durable relational schema
internal/assets/prompts/*.md  embedded global/profile operating contracts
internal/praector/*_test.go       native executable/state regression tests
```

## Where behavior belongs

Keep responsibilities separated:

- **CLI (`internal/praector/cli.go`)**: parse input, resolve project/context, validate operator actions, format output, and launch the scheduler. Every domain operation delegates to the shared service layer.
- **Shared service layer (`internal/praector/service.go`)**: one typed `Op(ctx, Input) -> Output` per CLI command that BOTH the CLI and the future MCP adapter call, so the surfaces cannot diverge. It performs durable domain reads/mutations via the existing store/workspace only; adapters own parsing/formatting/exit codes and process launching. The `serviceOps` registry maps each `commandHelp` entry 1:1 to an op; a parity test enforces this. It must not launch processes or introduce a second store/orchestration path.
- **Dolt store (`internal/praector/store.go`)**: durable entities, graph edges, state transitions, attempts/sessions/events/memory/decisions/PR/acceptance records.
- **Scheduler (`internal/praector/scheduler.go`)**: readiness, execution, retry/recovery, deterministic planning-gate enforcement, post-run verification, review/repair policy.
- **Planning policy (`internal/praector/policy.go`)**: auditable deterministic classification that sets mandatory pre-write safety gates.
- **Pull requests (`internal/praector/pull_request.go`)**: provider-specific PR lookup/create/open behavior and deterministic PR copy; no scheduler policy or merge semantics.
- **Workspace (`internal/praector/workspace.go`)**: branches, worktrees, checkpoints, integration, acceptance, cleanup.
- **Envelope (`internal/praector/envelope.go`)**: model-facing semantic contract/context compilation.
- **Harness (`internal/praector/harness.go`)**: launch/observe one disposable model/tool session. Do not move scheduling policy here.
- **MCP (`internal/praector/mcp/` + `mcp_server.go`)**: the MCP protocol core, loopback-only-by-default transport, and the tool/resource bridge over the shared service layer. It adds no orchestration/process-launch path; every MCP action delegates to a typed `Service` op. The bridge is driven off `commandHelp`/`serviceOps` so every CLI command projects to exactly one MCP tool (leaf) or resource (namespace / launch-only). Enqueue-only "execute" actions mirror the CLI `--detach` path and rely on the running daemon; privileged collection-finalizing tools remain default-off behind an independent `privileged` opt-in. The server-initiated SSE stream is another observation-only adapter surface: the domain-agnostic `mcp/` core owns only the GET gate/negotiation and the `logging/setLevel` protocol shape, while every stream, per-connection level, and Last-Event-ID replay decision lives in `mcp_sse.go`, fed by a non-blocking store emit seam (`Store.emitEvent`) wired by the daemon — it launches no process and bypasses no gate.

Add future harnesses behind the native harness boundary; do not scatter provider-specific branches through scheduler/store code.

## Change-impact checklist

When changing a subsystem, update the corresponding docs in the same change:

| Change | Update |
| --- | --- |
| CLI command/flag/output | `docs/CLI.md`, `.agents/skills/praector/references/cli.md` (derive the usage table from `internal/praector/help.go` `commandHelp`; enforced by `TestSkillCLICommandHelpCoversCommandHelp`), and README/OPERATIONS if user-facing workflow changes |
| Runtime global/profile prompt semantics | `internal/assets/prompts/global.md`, `docs/PROFILES.md`, `docs/AGENT_PROTOCOL.md`, possibly `docs/ARCHITECTURE.md` |
| Deterministic planning-gate policy | `docs/PROFILES.md`, `docs/AGENT_PROTOCOL.md`, `docs/ARCHITECTURE.md`, `docs/OPERATIONS.md` |
| Task Envelope/delegation/result schema | `docs/AGENT_PROTOCOL.md`, possibly `docs/ARCHITECTURE.md` |
| Gate-traceability validators, inherited directives, impact enumeration, oracle probes | `docs/AGENT_PROTOCOL.md`, `docs/ARCHITECTURE.md`, `docs/PROFILES.md`, `docs/OPERATIONS.md` (legacy-exception clearing), plus the affected `internal/assets/prompts/*.md` |
| Git branch/worktree/integration/PR/acceptance | `docs/WORKSPACES.md`, `docs/ARCHITECTURE.md` |
| Schema/state transitions/events/recovery | `docs/STATE_AND_RECOVERY.md`, `docs/ARCHITECTURE.md` |
| Install/config/operator workflow | `README.md`, `docs/OPERATIONS.md` |
| Repository/module architecture | `AGENTS.md`, `docs/DEVELOPMENT.md`, `docs/ARCHITECTURE.md` |
| Planned public/MCP/escalation direction | `ROADMAP.md`, plus the focused architecture/protocol docs when behavior lands |
| Version/release | `internal/praector/version.go`, `CHANGELOG.md` |
| CI workflow or release automation | `.github/workflows/ci.yml` / `release.yml`, plus `README.md` (release/download section), `docs/OPERATIONS.md` (operator release section), and `docs/DEVELOPMENT.md` (CI/release maintenance rules). Release behavior stays `workflow_dispatch`-only, `contents:write`, with no new repository dependency and no change to the existing `build`/`check`/`smoke`/`build-all` target behavior — the `release-bump`/`release-package` targets are additive |

Do not leave behavior discoverable only by reading source or old conversation history.

## Validation

Run before committing:

```bash
make check
```

For native/runtime changes also run `make smoke`.

When changing orchestration semantics, add tests that cover the durable behavior, not only a helper function. In particular, prefer integration-style tests for:

- parent/child workspace inheritance;
- review/repair loops;
- acceptance/divergence/idempotency;
- crash/restart recovery;
- read-only mutation enforcement;
- task/attempt/session state transitions.

## Collection pull-request boundary

A reviewed `COMPLETE` Collection may be published with:

```bash
praector collection pr COL-...
praector collection pr COL-... --refresh-copy  # explicitly refresh an existing open PR body

Implementation results should include `pr_summary` plus a concise `changes` array so `collection pr` can build reviewer-facing PR copy without a new model pass. Older results fall back to durable findings/evidence.
```

The PR head is always the Collection integration branch. The command may push/create/reuse an external GitHub PR, but it must not merge the target or synthesize another model task. PR metadata is durable state separate from `COMPLETE` and from direct acceptance. Reruns after a completed revision must update/reuse the same open PR rather than duplicate it.

## Collection acceptance boundary

Agents and the scheduler may produce a `COMPLETE` Collection, but they must not implicitly merge it into the Project base branch.

Operator flow:

```bash
praector collection diff COL-... --stat
praector collection accept COL-... --dry-run
praector collection accept COL-...
```

`--no-ff` is an explicit opt-in for a diverged target. Acceptance is stored in Dolt separately from execution state. Cleanup is optional and must not delete unaccepted branches.

## Documentation rule

For future agents: **treat the repository docs as durable project context**. Do not depend on this chat or prior model sessions to understand why the system works this way. If a design decision changes, encode it in the appropriate document and test.

After substantive repository writes, inspect the relevant `README.md` and `AGENTS.md` files before finishing. Update them when behavior, architecture, interfaces, developer workflow, constraints, conventions, or operational assumptions changed; if they remain accurate, leave them untouched rather than creating ceremonial churn.

`CHANGELOG.md` is different: **every repository change must update it.** Record in-progress work under `Unreleased`; when publishing a release, move the accumulated entries into the new version section. Do not put package release numbers or release-history prose back into README or focused docs.

### Single-flight plan-review handoff

A `WAITING` coordinator has already handed control to a blocking child/review and is not an active graph shaper. Never add a waiting coordinator as a prerequisite of a final `plan_review`. Coordinator-requested final review is single-flight: reuse an existing non-failed nonterminal `plan_review` and attach new evidence/gating edges atomically instead of creating a parallel review generation. A blocking plan-review caller must not also be a prerequisite of that same review; if the review currently waits on that active coordinator, final handoff atomically flips the edge direction.

### Dependency DAG and final plan-review convergence

`depends_on` is an acyclic DAG invariant. Before any hard edge is committed, Praector checks whether the dependent already reaches the proposed prerequisite transitively; if so the edge is rejected. This applies to ordinary graph mutations and to the atomic initial edge batch published with a new task.

`plan_review` remains a pre-write gate over durable implementation contracts. It may wait for prerequisite evidence (`explore`, `critic`, `research`, `advise`) but must not depend on `implement` execution or on a coordinator that is itself waiting, directly or transitively, on that review. Reconciliation repairs legacy coordinator/review cycles and collapses multiple unstarted final plan reviews to one newest surviving gate, rewiring waiting coordinators and implementations to that gate.

Fresh external evidence is a first-class planning input. When `planning_policy.research_required` is true, Praector creates fresh research alongside exploration, requires the critic to consume both, carries structured source/claim/oracle provenance in Task Envelopes, and includes completed research evidence in material-plan fingerprints. `RESEARCH_REQUIRED` is the durable escape hatch for critic/plan-review/review/advise uncertainty; workers must not substitute model memory for current evidence. Project capability `[capabilities] current_external_research = false` intentionally blocks such work. `EXPLORE_REQUIRED` is its repository-internal counterpart: when the decisive gap is answerable from the working tree rather than from outside it, the same specialists submit `explore_required` and wait on a bounded read-only exploration that reruns the same durable Task. The internal hatch intentionally has no capability gate, since local read-only discovery is always available. Each hatch is a bounded per-question fan-out (both `enforce*` twins share one core): every distinct question becomes its own parallel blocking child under one named content-identity helper and an internal per-caller LIVE-child cap, reusing the existing `depends_on` AND-barrier rather than any new resume path; the pass is a pure function of durable state so a restart or re-submission neither duplicates nor loses children, and a truncated pass emits one `ESCALATION_FANOUT_TRUNCATED` audit event.

Task attempts also record input lineage. If material planning/research/prerequisite lineage changes while implementation is running, its independent review is promoted to a reconciliation review against the current accepted state; do not bypass `RECONCILIATION_REQUIRED` by treating the old implementation assumptions as authoritative.

### Semantic review repair lineage

A successful implementation review with `verdict=fail` is terminal evidence of a real defect, not a protocol failure. Record it as `COMPLETE`, create repair implementation work that depends on that failed review, and after repair integration create a **new durable review Task/context**. The fresh review must independently verify the repaired candidate and carry `verifies` lineage for both the repair implementation and each original implementation verified by the failed review. That carry is now **deterministic scheduler wiring** at `Scheduler.ensureReview`, not reviewer/model behavior: the fresh review's original-implementation set is resolved regardless of how the failed review records it — a `verifies` edge into the failed review, a parent back-reference, or (for the coordinator-created shape from `praector task request --profile review`, which carries only `depends_on`) the failed review's own `depends_on` prerequisites that are completed `implement` tasks. The resolver additionally supersede-normalizes a source that is now SUPERSEDED (a bounded transitive `superseded_by` walk to the surviving COMPLETE implementation) and folds in the originals of a CHAINED failed review when a resolved source implementation is itself a repair depending on another `verdict=fail` review; both extensions are bounded by visited sets so no supersede or failed-review cycle can loop the walk. The verifies edges added there are graph edges only; they bypass the `depends_on` cycle guard by relation but never participate in the dependency DAG, and are idempotent across revision re-runs (a re-run reuses the same open fresh review with a stable edge count). This collapses the scheduler-created and coordinator-created failed-review shapes into one rule so a repaired Collection reaches `COMPLETE` rather than lingering `BLOCKED`. The carry is a **daemon-enforced invariant, not just trigger-time wiring**: the same original-set resolver extracted from `ensureReview` (`Scheduler.repairOriginalImplementations`) is reused by a retroactive backfill sweep (`Scheduler.backfillRepairLineageCarryEdges`) run from `Scheduler.reconcileCollection` over `BLOCKED` Collections, so a cycle that settled before the wiring existed, or straddled a daemon binary upgrade, self-heals — it adds only genuinely-missing carry edges (strict `ListEdges` pre-check), emits one `REPAIR_LINEAGE_BACKFILLED` event per healed carrying review, reaches multi-generation chains via a fixed-point loop, discovers carrying reviews through both the direct failed-review-`depends_on` shape and the lineage shape (see the scheduler sweeps invariant), never widens membership so a plain `depends_on` counts as coverage **through this fail-review-anchored sweep**, and leaves `ImplementationsMissingPassingReview` zero-diff. The passing planned-review deadlock (a `verdict=pass` review with only a `depends_on` link, no failed parent, which this sweep deliberately does NOT touch) is closed by the disjoint, coherence+`COVERAGE_GAP`-gated `Scheduler.backfillPlannedReviewCarryEdges` carry sweep and by creation-time verifies attachment at `Store.RequestTask`/`Store.AddDependency` — also graph-edge-only, coverage-rule zero-diff (see the scheduler sweeps invariant). Acceptance may retain historical failed reviews, but every completed implementation must have a later completed independent `verdict=pass`. Do not revert to the older model where the same failed review Task waits on and resumes after its repair.

### Acceptance-coherent planning

Critic and `plan_review` must block a graph that knowingly violates Collection MUST/MUST NOT, security, or acceptance requirements. Do not intentionally dispatch a known-bad implementation with the expectation that downstream review will repair it. Praector currently has no durable fault-injection/human/exec exception authorization; until such a mechanism exists, intentional acceptance contradictions remain blocking operator issues.
