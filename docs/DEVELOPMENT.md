# Developing Praector

[Documentation index](README.md) · [Architecture](ARCHITECTURE.md) · [Coding-agent guide](../AGENTS.md)

This document is for humans and coding agents changing the Praector codebase.

## Start with the invariants

Before changing behavior, read:

- [`ARCHITECTURE.md`](ARCHITECTURE.md)
- [`../AGENTS.md`](../AGENTS.md)

The most important invariant is:

> **Agents request durable work; they never own child-agent process lifecycle.**

Do not solve an orchestration problem by making model sessions more persistent or by reintroducing hidden background-agent ownership.

## Source layout

The native Go implementation is the primary runtime.

```text
cmd/praector/main.go              executable entry point
internal/praector/
├── cli.go                    CLI/operator/worker command surface
├── service.go                shared typed domain service layer (CLI/MCP parity seam)
├── config.go                 global/project configuration + MCP enable config
├── mcp_server.go             MCP tool/resource bridge over the shared service layer
├── mcp_sse.go                SSE stream registry/level/replay wiring (state kept out of the mcp core)
├── mcp/                      dependency-light stdlib MCP core + streamable-HTTP/SSE transport
├── store.go                  Dolt persistence + graph/state operations
├── store_status_snapshot.go  batched status read + shared terminal-decision cores
├── scheduler.go              execution/retry/recovery/review policy
├── policy.go                 deterministic planning/delivery classifier
├── envelope.go               Task Envelope/context compiler
├── workspace.go              Git worktrees/integration/acceptance/cleanup
├── harness.go                OpenCode harness adapter
├── pull_request.go           PR provider + deterministic PR copy
├── lock_unix.go              Unix file lock adapter
├── lock_windows.go           Windows file lock adapter
├── process_unix.go           Unix process-tree control
├── process_windows.go        Windows Job Object process-tree control
└── *_test.go                 native unit/integration tests
internal/assets/
├── schema.sql                schema embedded in the executable
├── envelope.md               embedded Task Envelope template
└── prompts/*.md              embedded global/profile contracts
```

`internal/assets/` is the sole embedded-asset source: the schema and prompts are authored directly there and the Go binary embeds them via `go:embed`. There is no second tree to sync against, so embedded-asset changes are reviewed as ordinary diffs rather than verified against another copy by an automated byte-identity check.

## Responsibility boundaries

### `internal/praector/cli.go`

Good place for:

- argparse surface;
- project/context resolution;
- user-facing validation;
- formatting status/output;
- commands that call durable services.

Avoid:

- embedding Git merge/worktree implementation;
- embedding scheduler loops;
- provider-specific process control.

### `internal/praector/service.go`

`Service` is the shared typed domain seam that BOTH the CLI `cmd*` adapters and
the future MCP adapter call for the same domain operations, giving command/surface
coverage parity ("now and always", decision DEC-28fcd38435) rather than a claim of
unrestricted behavioral parity. Each
`commandHelp` entry in `help.go` maps 1:1 to one typed `Op(ctx, Input) -> Output`
method via the `serviceOps` registry; `service_parity_test.go` enforces that
mapping in both directions.

Good place for:

- one typed domain op per CLI command, reusing existing `*Store` / `GitWorkspace`
  methods and deterministic policy classification;
- durable reads/mutations that an adapter would otherwise call inline.

Avoid:

- argument parsing, stdout formatting, or exit codes (adapter-only);
- scheduler/daemon process launching (the scheduler remains the sole launcher);
- external PR provider delivery and privileged accept/merge writes (adapter,
  opt-in); a second store or orchestration implementation.

### `internal/praector/mcp/` + `mcp_server.go` + `mcp_sse.go`

The MCP surface is another adapter over the same `Service` layer the CLI uses
(decision DEC-9997d2394f: dependency-light stdlib MCP core; defer the official
`modelcontextprotocol/go-sdk`). `internal/praector/mcp` is a pure protocol +
transport package (JSON-RPC 2.0 framing, MCP initialize/ping/tools/resources,
streamable-HTTP transport, loopback-only server constructor) that depends only
on the standard library and knows nothing about Praector's domain.
`internal/praector/mcp_server.go` is the bridge that maps MCP tools/resources
onto typed `Service` ops. The daemon hosts a **loopback-only (127.0.0.1)**
listener goroutine, started from `cmdDaemon` when enabled and fully decoupled
from the reconcile loop and `scheduler.lock`.

The bridge enumerates `commandHelp`/`serviceOps` (the same registry the CLI
parity test binds to) rather than a hand-maintained list, so every CLI command
projects to exactly one MCP surface item — a callable tool for a leaf command, a
readable resource for a command namespace or the launch-only `daemon` command —
giving command/surface coverage parity (the two surfaces cannot drift, "now and
always") rather than a claim of unrestricted behavioral parity. Read-only commands and
pass-through queue writes reuse the identical gated `Store`/workspace methods;
privileged write tools (explicit-root project `init`/registration, plus the
collection-finalizing `collection pr`/`accept`/`cleanup`) are gated behind a
separate default-off `privileged` opt-in. `pr`/`accept` only run the durable
validation and return the resulting plan (never push/merge/accept), while
`cleanup` performs real worktree/branch removal and `init` performs real project
registration/filesystem changes.

Protocol honesty and local security live at deterministic seams: `mcp/server.go`
advertises only the implemented protocol revision and answers a well-formed
`initialize` naming a non-empty older/newer/unknown revision with a counter-offer —
a successful result advertising the implemented revision, never echoing the
client's request (Invalid-params is returned for a missing/empty, non-string, or
malformed `protocolVersion`, the missing/empty edge being a documented fail-closed
hardening);
`mcp/transport.go` requires a matching `MCP-Protocol-Version` header on
post-`initialize` requests and validates the request Host/Origin as a loopback
authority before dispatch (HTTP 400 / 403 respectively), rejecting a foreign,
literal `null`, or otherwise-opaque Origin; a collection-only context resolves its
owning project through a fail-closed store-backed resolver rather than the daemon
cwd, layered on the unchanged `IsLoopbackAddr` socket-bind gate. The
bridge adds no daemon-cwd fallback (an operation inferring a project requires an
explicit `PRJ-*`/`COL-*`/`T-*` id), `init` requires an absolute `root_path`, and
resources advertise accurate content types (`application/json` for JSON listings,
`text/plain` for CLI/help text). The authoritative independent conformance oracle
is an official MCP client (the Inspector CLI via
`TestMCPOfficialClientInteroperability`, or a Tier-1 SDK); Praector's own
in-process Go tests exercise the same live loopback
listener from an external-style client but are not themselves authoritative conformance.

The server-initiated **event stream** is another observation-only adapter surface
(decision DEC-17fa4b4aff). `mcp/transport.go` owns only the GET gate and Accept
negotiation (a `GET` that advertises `Accept: text/event-stream` opens SSE; any
other `GET` still gets `405`, and the whole GET path runs through the same
authority/version gate hoisted above method dispatch, so `GET` security is
byte-for-byte identical to `POST`), and `mcp/server.go` owns only the
`logging/setLevel` method shape plus the conditional `logging` capability.
**Every stream, per-connection level, and Last-Event-ID replay decision lives in
the wiring-layer `mcp_sse.go`** (the `sseHub`: registry, atomic per-stream level,
bounded side-channel, `drain` fan-out, and the fixed `event_type`→level map),
fed by the store's non-blocking `Store.emitEvent` seam and never inside the
domain-agnostic `mcp/` core. The stream carries only `notifications/message`
frames (never a JSON-RPC response), launches no process, and bypasses no gate;
a stalled or disconnected client can at most drop and close its own stream
because fan-out happens outside the Dolt file lock.

Good place for:

- JSON-RPC/MCP protocol framing and the streamable-HTTP transport (`mcp/`);
- tool/resource definitions that delegate to a single typed `Service` op, driven
  off `commandHelp`/`serviceOps` (`mcp_server.go`);
- enqueue-only "execute"-style actions that create durable work via the same
  `CreateCollectionWithCoordinator`/`CreateTask` Store paths as the CLI `--detach`
  path and rely on the running daemon.
- the SSE observation stream (registry, per-connection level, replay, drain
  fan-out, event→level map) in the wiring-layer `mcp_sse.go`, fed by the store's
  non-blocking emit seam.

Avoid:

- constructing a scheduler, launching worker processes, or running a collection
  inline (the single-owner invariant; enforced by a source-level test);
- binding any non-loopback address, or introducing auth/identity (deferred
  boundary, decision DEC-aacb7bfc23);
- a second store/orchestration path or any bypass of policy/review/acceptance;
- stream/level/replay state inside the domain-agnostic `mcp/` core (it stays
  stdlib and state-free; wiring owns those decisions — DEC-17fa4b4aff).

### `internal/praector/store.go`

Good place for:

- durable CRUD/state transitions;
- graph relationships;
- task/attempt/session records;
- memory/decisions/events;
- semantic Dolt commit boundaries.

The `events` write funnel is also a fan-out seam (DEC-48d49461e1): all durable
event writers — `Store.Event` plus the inline `INSERT INTO events` sites — route
through one `emitEvent` helper whose publish is a **non-blocking enqueue** to a
bounded side-channel (drained by the wiring layer outside the Dolt file lock),
so `SetTaskStatus`/`SetCollectionStatus` status-transition events reach the MCP
SSE stream without ever blocking the write path on a slow consumer.

Avoid:

- OpenCode parsing;
- Git file operations;
- long-running scheduler logic.

### `internal/praector/scheduler.go`

Good place for:

- readiness/execution;
- retries;
- stale-session recovery;
- post-run verification;
- auto-review/repair policy;
- collection reconciliation.

Avoid:

- provider-specific subprocess details;
- ad hoc direct SQL when a store operation belongs in `store.go`;
- asking the model to perform deterministic scheduling/recovery work.

### `internal/praector/store_status_snapshot.go`

Good place for:

- the batched `Store.loadCollectionRows` status read built on `QueryMany`/`queryManyLocked`;
- the pure status-decision cores (`terminalStateForCollection`,
  `implementationsMissingPassingReviewFromRows`, `repairSupersededReviewLineageFromRows`,
  `reconcileRevisionsFromRows`, `criticRevalidationFromRows`) that the cid wrappers in
  `store.go` delegate to, keeping one decide implementation for both `Service.Status` and
  the scheduler/claim/delivery/`CollectionShow`/`CollectionRevise` callers;
- the `reconcileCollectionSnapshot` write-then-decide routine behind `Service.Status` and behind the daemon's tick tail (`Store.reconcileCollectionBatched`, the batched sibling of `Store.UpdateCollectionTerminalState` that `Scheduler.reconcileCollection` calls instead of the per-query wrapper).
- the one per-Collection recovery-sweep cooldown at the `Scheduler.reconcileCollection` call site (`Scheduler.recoverySweepDue`): a cadence gate, not a semantic one — it must stay one all-or-none block around the sweeps (never inside a sweep body), while readiness, staging, reconciliation and the terminal recompute stay per-tick.

Avoid:

- a second copy of the terminal/reconcile/critic decision logic (the cid wrappers must delegate, not fork);
- merging the two differently-ordered task loaders (`ListTasks` `ORDER BY created_at` vs
  `materialPlanFingerprintLocked` `ORDER BY created_at,id`);
- `-b`/`-r jsonl`/BEGIN-transaction changes to the batched read; schema or index changes.

### `internal/praector/pull_request.go`

Good place for:

- provider abstraction for external pull requests;
- GitHub `gh` invocation;
- deterministic PR title/body assembly from durable results.

Avoid:

- scheduler/task-graph policy;
- silently merging/accepting Collections;
- storing provider credentials in Praector state.

### `internal/praector/workspace.go`

Good place for:

- branch/worktree creation;
- checkpoints;
- integration;
- acceptance and operator-driven pre-acceptance revision;
- cleanup;
- Git safety checks.

Avoid:

- task graph policy except where needed to choose an integration target;
- OpenCode process lifecycle.

### `internal/praector/envelope.go`

Good place for:

- runtime role contract;
- compiled durable context;
- delegation/result instructions.

Avoid:

- putting correctness-critical enforcement only in prompt text;
- dumping entire historical logs/conversations into every Attempt.

### `internal/praector/harness.go` and platform adapters

Good place for:

- one disposable harness run;
- provider-specific CLI/API arguments;
- provider-specific output/session parsing;
- process environment and permission injection.

Avoid:

- graph creation;
- scheduler policy;
- Git integration;
- persistent organizational state.

## Adding another harness

Praector currently exposes OpenCode. A future harness should implement the native harness boundary and be selected through configuration.

Do not add conditionals like:

```python
if harness == "x":
    ...
elif harness == "y":
    ...
```

throughout scheduler/workspace/database code.

Keep these dimensions independent:

```text
profile = implement
harness = opencode
model   = local/qwen-code
```

## Changing the agent protocol

When changing profiles, Task Envelope fields, delegation semantics, or result schema:

1. update the relevant `internal/assets/prompts/<profile>.md` role contract;
2. update `internal/praector/config.go` if the profile set changes;
3. update `internal/praector/envelope.go` when context composition or common protocol changes;
4. add/update tests in `internal/praector/*_test.go` (profile/envelope/integration coverage);
5. update [`PROFILES.md`](PROFILES.md) and [`AGENT_PROTOCOL.md`](AGENT_PROTOCOL.md);
6. update [`ARCHITECTURE.md`](ARCHITECTURE.md) if the authority/lifecycle model changed;
7. update [`CLI.md`](CLI.md) / [`OPERATIONS.md`](OPERATIONS.md) when commands/configuration change, and the repo-local skill CLI reference `.agents/skills/praector/references/cli.md` (derive its usage table from `internal/praector/help.go` `commandHelp`; kept in sync by `TestSkillCLICommandHelpCoversCommandHelp`).

Prompt guidance is not enough for safety-critical rules. Pair it with deterministic permissions/state validation where possible.

## Changing task/graph semantics

Graph changes should preserve explicit lineage.

Current important relations:

- `depends_on`
- `spawned_by`
- `verifies`
- `superseded_by`

If adding a relation, define:

- direction (`from`/`to` meaning);
- whether it affects readiness;
- whether it affects acceptance;
- whether it is lineage-only;
- how it should appear in context/graph output.

Add tests for restart/retry behavior when applicable.

## Changing workspace semantics

Read [`WORKSPACES.md`](WORKSPACES.md) first.

At minimum, test:

- original checkout remains untouched;
- correct base commit is used;
- inherited child integrates into parent, not Collection;
- independent implementation integrates into Collection;
- read-only Task mutation is rejected/rolled back;
- read-only envelopes require baseline-aware workspace hygiene so ordinary verification byproducts are cleaned without erasing pre-existing/candidate state;
- conflicts fail safely;
- acceptance does not silently switch/dirty the user's checkout;
- PR publication uses the Collection branch, is idempotent, and does not call acceptance.

## Changing state/schema

Read [`STATE_AND_RECOVERY.md`](STATE_AND_RECOVERY.md) first.

Schema changes must consider existing local Dolt repositories. `bootstrap()` currently creates missing tables and performs limited invariant repair; it is not a full migration framework.

When adding a durable field/table, decide:

- bootstrap behavior for existing state;
- whether old rows need repair/defaults;
- which transitions deserve semantic Dolt commits;
- which events should be emitted;
- how status/recovery logic behaves after a crash between writes.

## Acceptance changes

Acceptance is a privileged post-execution lifecycle action, not normal scheduler work.

Preserve:

- explicit operator/policy invocation;
- completed/passing review requirement;
- clean Git state validation;
- fast-forward-only default;
- explicit opt-in for merge commits;
- idempotency;
- durable audit record;
- conservative cleanup.

Acceptance tests live in `internal/praector/*_test.go`; durable human-revision lifecycle tests are covered there too; Git integration tests remain in workspace coverage.

## Versioning and changelog

The native executable version is the single source of truth:

```text
internal/praector/version.go      native executable version
```

Release history belongs only in `../CHANGELOG.md`, not README or focused docs. Every repository change updates the changelog: add in-progress work under `Unreleased`.

Publishing is automated rather than hand-edited. A manual `workflow_dispatch` of the repository's `Release` workflow cuts a release by running `make release-bump VERSION=X.Y.Z`, which moves the `Unreleased` entries into a dated `## [X.Y.Z] - YYYY-MM-DD` section, sets the `Version` constant, builds, packages, pushes `main` plus the `vX.Y.Z` tag, and publishes the GitHub Release. Both Makefile targets are additive and locally runnable, so a release can be rehearsed without publishing anything. The full operator procedure, re-run semantics, and partial-failure recovery are in [`OPERATIONS.md`](OPERATIONS.md#cutting-a-release).

Do not reintroduce a manual "move the entries when publishing" commit — the automation owns that step. If the workflow is genuinely unavailable, the manual equivalent is still `git tag` plus `gh release create` on the commit whose subject is `Release X.Y.Z`.

### CI and release workflow files

```text
.github/workflows/ci.yml        push/PR CI: make check on ubuntu, smoke on macOS/Windows
.github/workflows/release.yml   the manual release job described above
```

Three maintenance rules follow from these files:

- **The smoke steps and build flags exist in two places.** The `Makefile` is
  the canonical definition, and the macOS/Windows legs of `ci.yml` re-implement
  the same six `make smoke` invocations plus the `CGO_ENABLED=0 go build
  -trimpath -ldflags="-s -w"` flags directly, because GNU make is not
  preinstalled on `windows-latest` and is not manifest-guaranteed on
  `macos-latest`. That duplication is the only drift risk in this setup:
  editing the `smoke` target or the build flags without editing `ci.yml` leaves
  those two legs exercising something other than what the Makefile does. The
  release job cannot drift, because it calls `make check`, `make build-all`, and
  `make release-package` instead of repeating them.
- **The workflow files are the only CI/release behavior.** Nothing in the Go
  code, CLI, or MCP surface knows about GitHub Actions, and no workflow may add
  a trigger that runs untrusted pull-request code (`pull_request_target`,
  `workflow_run`) or request an extra token scope. The release entry point stays
   `workflow_dispatch` only.
- **The bundled Dolt version is pinned, not fetched "latest".** `make
  release-package` reads a single Dolt version tag and five per-platform sha256
  digests from `DOLT_VERSION`, builds each download URL from that tag path, and
  verifies the checksum before anything enters an archive. To bump Dolt, edit
  the `version=` tag in `DOLT_VERSION` and refresh the five digests from that
  release; never introduce a `latest` fetch or a second config knob. This adds
  a network dependency to the release job (public GitHub assets, no new token
  or permission scope); a fetch/checksum failure aborts fail-loud with no
  partial archive, so a re-dispatch simply retries. The runtime resolver
  (`resolveDolt`) reads no Dolt version itself — it only locates a binary via
  `PRAECTOR_DOLT` → bundled → `PATH`.

## Documentation maintenance

Documentation is part of the implementation contract.

When behavior changes, update the focused doc in the same change:

| Behavior | Document |
| --- | --- |
| CLI | `CLI.md`; also `.agents/skills/praector/references/cli.md` (from `internal/praector/help.go` `commandHelp`; enforced by `TestSkillCLICommandHelpCoversCommandHelp`) |
| profile roles/prompts | `PROFILES.md` |
| Envelope/delegation/result | `AGENT_PROTOCOL.md` |
| Git/worktrees/integration/acceptance | `WORKSPACES.md` |
| schema/state/events/recovery | `STATE_AND_RECOVERY.md` |
| install/operator workflow | `OPERATIONS.md` |
| architectural boundary | `ARCHITECTURE.md` |
| repo guidance for agents | `../AGENTS.md` |

Root `README.md` should remain an approachable entry point, not become the only complete reference.

## Tests

Run:

```bash
make check
```

Focused targets:

```bash
make test-go
make smoke
```

Current test areas include:

- OpenCode permission/invocation/environment behavior, including cwd/`PWD` synchronization;
- failed-task replacement/retry semantics;
- runtime profile prompt loading/capability contract;
- Task Envelope contract;
- project marker/config round trip;
- harness factory boundary;
- workspace inheritance/integration;
- acceptance validation and CLI safety defaults;
- utility behavior;
- documentation discoverability.

### Testing philosophy

Prefer tests at the boundary where the invariant matters.

Examples:

- If changing acceptance, create a real Git graph and prove divergence/refusal/idempotency.
- If changing inherited delegation, use real worktrees and prove child changes land in the parent branch first.
- If changing recovery, simulate stale Session/Attempt state and prove a fresh Attempt can resume from durable Git state.
- If changing read-only enforcement, prove unauthorized mutation cannot become integrated state.

## Integrated verification tests

Keep plan assembly and the generation digest in `verification.go`, expression and interaction rules in `verification_limits.go` and `verification_interactions.go`, the shared terminal decision and staging in `verification_gate.go`, revision grouping in `verification_revision.go`, evidence reuse in `verification_reuse.go`, and fixed runner protocols and batching in `probes.go` and `probe_batch.go`. Update the [verification matrix](VERIFICATION.md) whenever check IDs or interpretation change. Large verification results use the Dolt bootstrap stdin transport for SQL mutations over 12 KiB. Include an oversized, quoted result in storage tests. Keep the snapshot query count constant and treat model-supplied outcomes as untrusted. In `verification_limits.go`, inspect SQL statements separately from application bounds. Test quoted values, added lines, read-only queries and fixture exclusions alongside real write shapes.

```bash
go test ./internal/praector -run 'Test(Verification|IntegratedVerification|BasicVerification|ManagedProbe|ProbeSelector)'
```

The regression contract uses mismatched public and backend limits and independent comparison controls. Run with Git, Go and Python with pytest on PATH to exercise positive, missing, skipped and failing selections. The project runner fixture uses a temporary repository and an operator adapter. PR delivery uses a local provider double.

## Manual smoke test

A useful end-to-end smoke objective is:

```text
Add a small /hello JSON endpoint, tests, and documentation.
```

Expected lifecycle:

```text
coordinator COMPLETE
implement   COMPLETE
review      COMPLETE (verdict=pass)
challenge   COMPLETE (strict endpoint check)
verify      COMPLETE (test receipts for the integrated commit)
Collection  COMPLETE
```

Then:

```bash
praector collection accept COL-... --dry-run
praector collection accept COL-...
```

Verify:

- base branch contains accepted result;
- original checkout was not mutated during worker execution;
- acceptance is visible in `praector status` / `praector collection show`;
- re-acceptance is idempotent.

## Harness environment compatibility

The OpenCode harness must preserve the parent environment by default. Do not remove `PATH`, `VIRTUAL_ENV`, provider helper variables, or wrapper state at the harness boundary unless the behavior is explicitly opt-in and covered by a live compatibility test. `PWD` should match the actual task worktree.

## Planning-policy changes

Deterministic planning-gate classification lives in `internal/praector/policy.go`; scheduler enforcement lives in `Scheduler.enforcePlanningPolicy`. Keep the classifier conservative and auditable. Delivery intent must handle normal conversational mutation requests, not only first-token imperatives. Non-trivial implementation requests receive a plan-review floor; external integration/contract-sensitive changes may require critic as well. A policy change should add tests for the exact regression wording, a generalized positive trigger, and a simple objective that remains ungated. Do not move the decision entirely into prompts: the point of this layer is that mandatory independent review cannot be waived by the planner it is meant to review.

### Atomic task publication

A requested task is not scheduler-visible until its initial graph contract is durable. Praector writes the task row, initial `depends_on` edges, `spawned_by` edge, blocking child-to-parent edge, and parent `WAITING` transition under one state lock and semantic commit. This prevents a concurrent scheduler from claiming a task in the gap between task creation and dependency attachment. Coordinator-requested `plan_review` is always a blocking handoff and automatically carries the latest non-superseded critic as a dependency when one exists.

### Gate-traceability changes

Directive traceability and impact enumeration intentionally reuse the research-consistency plumbing rather than adding a parallel mechanism:

- ancestor traversal uses the same unlocked/locked pair convention as research (`DirectiveAncestors`/`directiveAncestorsLocked`); pick the variant each seam already uses, because the unlocked variant recursively takes the store lock and deadlocks under an already-held lock;
- validators are pure functions in `policy.go` shaped like `ValidateResearchConsumerResult` with identical `requirePass` (pass-only) semantics, wired at the same seams: `SubmitResult`, the claim-time planning barrier, and acceptance; a scheduler-side observation only records `DIRECTIVE_TRACEABILITY_GAP` events and never rewrites history;
- directive ids derive purely from persisted `result_json` order (`<task>:<kind>:<ordinal>`) so revalidation/reconciliation re-match prior dispositions; never hash model-facing text or collide with the research `<task>:<claim>` reference form;
- retroactive enforcement at the read/acceptance seams honors the single-decision escape hatch (`LegacyGateTraceabilityMarker`); submission is always strict;
- prompt text for the result fields is authored directly in `internal/assets/prompts/`.


### Planning-race regression tests

Tests cover the scheduler race where an implementation row exists before a later coordinator call creates plan review. The suite verifies claim-time refusal before review, rejection of stale or unlinked reviews, required-critic inclusion, active-coordinator blocking, atomic plan-review-to-implementation edge publication, automatic coordinator finalization after a passing final blocking review, and fallback-review deferral while a coordinator remains active. The suite additionally tests stable material-plan fingerprinting, plan-review/write refusal under a stale critic, fresh critic/coordinator insertion after a material change, and repeated critic rounds when revalidation incorporation changes the material plan again.

Semantic-repair tests also require a genuine `review verdict=fail` to become terminal historical evidence, repair work to depend on that review, and repair integration to create a **fresh review Task/context** that verifies both original and repair implementation lineage. Acceptance tests allow historical failed review evidence only when every completed implementation is covered by a later independent passing review. Prompt-contract tests require critic/plan-review to block implementation contracts with known acceptance violations instead of relying on downstream repair.


## Runtime prompt hierarchy

`internal/assets/prompts/global.md` is the mandatory engineering contract inherited by every runtime profile. `internal/assets/prompts/<profile>.md` files specialize role behavior. `internal/praector/envelope.go` composes the effective prompt and must keep the global contract above the role-specific contract.

When changing global prompt semantics, update `docs/PROFILES.md`, `docs/AGENT_PROTOCOL.md`, relevant role prompts/tests, and repository README/AGENTS documentation in the same change. Do not duplicate the entire global contract into role prompts or material task objectives; reinforce only role-specific enforcement behavior.

### Dependency DAG invariant and plan-review convergence

Any change to task/graph semantics must preserve acyclicity of `depends_on`. Use the store helpers rather than writing hard edges directly. Tests for graph changes should cover both a one-hop cycle and a transitive cycle, plus any recovery path that rewires or supersedes tasks.

For pre-write planning, maintain exactly one effective final `plan_review` gate for the current graph. It may depend on evidence tasks but not on implementation execution or on a coordinator that reaches back to the review. Recovery tests should prove that legacy multi-node cycles converge by removing review-side coordinator back-edges, collapsing redundant unstarted plan reviews, rewiring dependents, and terminalizing waiting coordinators after the surviving review passes.


### Single-flight plan-review regressions

Planning-policy tests must cover the handoff distinction between active graph shapers and terminal handoff waiters. `WAITING` coordinators must never be added as prerequisites of the final review they await. Request-path tests must also prove that a coordinator asking for another final review reuses an existing non-failed nonterminal gate, strips caller-as-prerequisite input, attaches new evidence, and does not publish a parallel review task. Include the scheduler-strengthened case where `coordinator -> plan_review` already exists and final handoff must atomically flip it to `plan_review -> coordinator`.

### Legacy cycle migration tests

When changing dependency semantics, test both modern write-time rejection and migration of already-persisted bad graphs. Legacy repair must be conservative: auto-remove only edges whose invalidity follows from Praector protocol, leave unknown cycle shapes untouched, and verify daemon fault containment so a quarantined Collection cannot prevent unrelated Collections from reconciling or running.


## Pull-request copy regressions

When changing `praector collection pr`, keep tests for both result generations:

- current implementation results with explicit `pr_summary` and `changes` must render those reviewer-facing fields directly;
- older results without `changes` must recover multiple concrete change bullets from durable findings/evidence rather than collapsing to the implementation task title;
- verification remains grounded in passing independent review evidence and unresolved items remain durable-result derived.

## Research/evidence policy tests

Changes to planning classification must test both positive and negative research triggers. External/current protocol/provider/regulatory/dependency work should exercise `explore + research -> critic -> coordinator`; purely local work must prove it does not incur unnecessary external research. Deterministic research tests should cover source authority levels, stable claim ids (including cross-task collision qualification), durable exception-decision validation, claim-backed directives, Task Envelope `inherited_research_constraints`, exact inherited-directive preservation, per-claim `research_consistency` dispositions, active-generation revalidation of legacy consumer traces, authoritative-oracle enforcement for external-conformance review, research-result fingerprint staleness, `RESEARCH_REQUIRED` resume behavior, capability-unavailable blocking, the analogous `EXPLORE_REQUIRED` resume/per-question-identity-fan-out/cap-drain/negative-routing coverage, and implementation input-lineage reconciliation.
