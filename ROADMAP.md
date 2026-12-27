# Praector roadmap

Praector is usable today as a local, durable control plane for delegated agent work. The roadmap focuses on making that core safer to operate broadly, exposing it through MCP, and adding a durable human/executive escalation layer without weakening the existing task, review, recovery, and acceptance invariants.

This roadmap describes direction, not guaranteed release dates. Items move only after they have durable tests and, where appropriate, real black-box validation.

## Integrated verification follow-up

[Collection verification](docs/VERIFICATION.md) now runs named tests and records evidence on the integration commit. Track real-world false positives from numeric heuristics, missed downstream constraints and additional runner needs. Compare defect detection and time spent at each level before extending automatic escalation.

## 1. Public-repository and general-use hardening

### Release and repository readiness

- Publish the renamed Praector repository with reproducible release artifacts and checksums.
- Add GitHub Actions for Go tests/vet, parity/smoke checks, and Linux/macOS/Windows build artifacts.
- Keep `CHANGELOG.md` as the release history and require it to be updated for every behavioral, code, prompt, workflow, or documentation change.
- Add contributor/release guidance as outside contributors begin using the project.

### Real-world dogfooding

- Use Praector to implement and review ordinary changes to Praector itself.
- Prefer real repositories and realistic objectives over synthetic endpoint tests for continuing validation.
- Capture operator/agent UX problems that are technically correct but difficult to understand, then improve observability without weakening durable semantics.

### GitHub pull-request delivery hardening

Exercise `praector collection pr` beyond the current happy-path coverage:

- create and publish a new PR;
- reuse an existing PR idempotently;
- `--refresh-copy` after reviewed revisions;
- draft/non-draft behavior;
- base/remote selection and unusual default-branch layouts;
- push/authentication failures and retry behavior;
- already-merged/closed PR handling;
- preservation of human-edited PR copy unless explicitly refreshed.

### Parallel and long-running workload testing

- Stress multiple independent Collections running concurrently.
- Exercise bounded worker saturation, read-only and write tasks, retries, and simultaneous integration branches.
- Test daemon restart/crash recovery while several Collections are active.
- Validate cleanup and stale-worktree handling after interrupted parallel work.

### Recovery and state operations

- Document and automate Dolt backup/export/restore for Praector state.
- Add a safe diagnostic/export command suitable for support and disaster recovery.
- Validate restore onto a fresh machine/repository checkout.
- Define retention/cleanup rules for old logs, attempts, sessions, worktrees, and accepted Collections.
- Resolve the project-identity edge case where a recreated repository path can conflict with an older durable Project registration.

### Remaining black-box acceptance tests

- Naturally exercise semantic implementation failure -> failed review -> repair -> **fresh durable post-repair review Task** in a real run. Automated regression coverage already exists; the goal is live end-to-end evidence without intentionally instructing an agent to violate acceptance requirements. Now reachable: the post-repair review's `verifies` carry is a **daemon-enforced invariant** — wired by `Scheduler.ensureReview` at integration time and retroactively backfilled by `Scheduler.backfillRepairLineageCarryEdges` in the daemon's per-tick `BLOCKED` reconcile — so a failed-then-repaired Collection reconciles to `COMPLETE` on its own even if the cycle settled before the wiring existed; the live fail-to-repair-to-fresh-review black-box evidence can be harvested from a naturally-occurring run rather than a constructed one.
- Continue crash/restart tests around narrow task/session handoff boundaries.

## 2. Platform support

Praector has been exercised on **Linux and macOS**. The release build already targets Linux, macOS, and Windows on amd64/arm64.

Near-term platform work:

- run the complete native runtime/daemon/worktree/crash-recovery suite on Windows;
- validate Windows process-tree termination, file locking, paths, Git worktrees, Dolt, OpenCode invocation, and cleanup behavior;
- publish Windows-specific installation/troubleshooting notes;
- maintain Linux/macOS regression coverage while Windows reaches the same supported-runtime bar.

The goal is full Windows support, not a permanently experimental port.

## 3. Evidence-aware orchestration quality

Praector should treat current external evidence as durable planning input when correctness depends on changing reality rather than model memory. The current baseline can require fresh research alongside repository exploration, feed both into critic and plan review, record structured source/claim provenance, and stale material planning when accepted external evidence changes.

Continue hardening this layer through real dogfood runs:

- expand deterministic freshness classification without making purely local work pay an unnecessary research cost;
- improve authoritative-source selection and contradiction handling for standards, APIs, vendor behavior, laws/regulations, security guidance, and current events;
- exercise `RESEARCH_REQUIRED` round-trips raised by critic, plan-review, review, and advise tasks;
- prefer official/reference/provider verification oracles for external contracts, while distinguishing them from implementation-owned black-box tests;
- stress prerequisite/evidence lineage changes while downstream implementation is already running, including reconciliation and fresh-review behavior;
- extend capability-aware routing beyond current external research as additional harness capabilities become relevant;
- improve operator visibility into why research was required, which evidence made a plan stale, and why reconciliation was triggered.

The design goal is traceable reasoning rather than more ceremony: authoritative evidence should be able to flow into durable claims, planner directives, implementation contracts, and independent verification without silently changing meaning along the way.

### Deferred from the gate-traceability change

The directive-traceability / sibling-effect / review-carry-over / oracle-probe change deliberately stopped short of the following; each was designed to stay possible without a rearchitecture:

- per-collection measurement gates: code-coverage thresholds, `-race` in a Collection gate, goroutine-leak detection, and mutation testing — these need target-project build integration and a new external dependency;
- a machine-proof of sibling-effect enumeration completeness (the current `impact_enumeration` is deliberately human-auditable/falsifiable, not provable) and coverage instrumentation behind it;
- a dedicated directives/claims durable table or ledger; directives and claims intentionally stay inside `task.result_json` and could be lifted into a table only if result-JSON harvesting stops scaling;
- any new CLI command/flag/output or MCP read surface for the traceability ledger — the existing gates were wired so `commandHelp`→`serviceOps`→`mcpSurface` parity stays untouched;
- richer operator tooling around the `Legacy gate-traceability exception` decision (e.g. a first-class waiver command instead of `praector decision add`).

### Deferred from the gate-traceability enforcement hardening

The derived-knob / scoped-legacy / live-seam / evidence-floor change deliberately stopped short of:

- machine-proof of the derived candidate list's completeness: `DeriveConfigCandidates` is a narrow, human-falsifiable heuristic (flag literals, env-var names, config/table keys, setting-like keys, with documented git-flag and common-env exemptions), not a static-analysis knob inventory;
- a machine-proof of sibling-effect enumeration completeness and coverage instrumentation behind it (unchanged from the list above);
- per-collection measurement gates: code-coverage thresholds, `-race` in a Collection gate, goroutine-leak detection, and mutation testing;
- an actor/origin column on `decisions`: the legacy escape's operator ownership is enforced by the schema-free discriminator (collection-scoped + names-collection + `task_id IS NULL`) instead of a real actor attribution;
- the follow-on (durable decision **DEC-cada832e82**): replacing the objective-regex intent classifier with a persisted, declared, and diff-derived classification so a phrasing choice cannot silently remove a security or external-conformance gate — this change deliberately kept classification call sites readable and did not touch the regex verb lists.

### Deferred from the risk-category planning-gate change

Making the planning risk gates fire from the detected category rather than the objective's verb deliberately stopped short of:

- **an operator override / waiver for pre-cutoff collections**: `GateCoherenceCutoff` (`2026-11-12`) is a fixed constant and the verb-legacy branch is unconditional for older collections; there is no `praector decision` waiver that re-derives an existing collection's gates on the coherent path (the accepted escalation here is an explicit, dated forward-scope, not a per-collection knob);
- **semantic-synonym destructive detection**: the destructive detector was widened morphologically (inflections of `delete`/`drop`/`purge`) but not semantically — `removal`, `cleanup`, `prune`, `wipe`, `deprecate` still do not set the destructive category, a deliberately scoped known gap rather than silently broadened matching;
- **`\bserver\b` / `\bsecurity\b` precision calibration**: those broad-term triggers remain intentionally conservative and may over-flag; tuning their false-positive rate against real corpus distribution is deferred;
- **a diff-derived post-write risk floor**: the classifier still reads only the objective text; deriving the gate from the integrated diff (the way the knob validator derives candidates) so an implementation that grows risk its objective never mentioned cannot slip a gate is deferred;
- **persisting the classification / collapsing the legacy branch (DEC-cada832e82)**: the coherent-vs-verb decision is still a pure in-memory boolean recomputed from `created_at`, not a stored per-collection field, and the historical verb-ANDed branch is kept rather than deleted so pre-cutoff behavior is provably unchanged — removing it (and the parallel classifier path) is the follow-on;
- **a dedicated `threat_model` stage or `intent_classification` escalation**: the threat-model signal currently feeds `plan_review` rather than running as its own read-only profile/stage, and uncertain objectives are not yet escalated to an explicit classification task.

### Classifier-blind-spot planning floors

The objective-text classifier can silently miss risk (a real case: an "Analyze and deep dive … CloudFormation parameter" objective matched neither a mutation verb nor any risk pattern, so an implement ran before its plan review). The mitigation taken and the parts still open:

- **LANDED — the artifact-derived plan-review claim floor**: independent of the classifier, an `implement` in a coherent (post-`GateCoherenceCutoff`) Collection is never claimable until its latest `plan_review` reaches a terminal passing decision (`verdict: pass`), and the missing final review is auto-staged for a write-bearing collection even when every gate classified false; a `WAITING` coordinator no longer suppresses that staging. The classifier itself is untouched (the floor is meant to hold even when the classifier is wrong), the floor is coherence-scoped so pre-cutoff behavior is byte-identical, a floor-held claim is recorded as `PLAN_REVIEW_FLOOR_HELD`, and no schema/policy field/capability/knob or preemption of a running attempt was introduced.

Deliberately still deferred (this change only closes the plan-review ordering gap, not the classifier's blind spot itself):

- **classifier detection of the miss**: making the regex/pattern set itself recognize compound camelCase tokens (so `\bcloud\b` would match `CloudFormation`, and analogous `\bserver\b`-style camelCase boundaries are handled) rather than relying on the floor to cover a still-blind classifier;
- **an infra/deploy risk category**: CloudFormation/terraform/parameter/deploy-style work has no dedicated category today, so its gates fire only via the floor or an incidental match, not a first-class detection;
- **a zero-gate audit record**: there is still no dedicated durable event that names "this coherent collection classified all four gates false" on its own (only the plan-review floor's `PLAN_REVIEW_FLOOR_HELD` and the policy path's `PLANNING_POLICY_ENFORCED` are emitted, neither of which is a standalone zero-gate marker);
- **preemption / termination of an already-running attempt**: the floor holds a claim before it starts; it never preempts or stops a session already past the claim, so a claim-before-staging race window on a task that raced into RUNNING before the staging pass is not addressed;
- **closing the staging-before-claim race**: the store claim floor is a defense-in-depth backstop while the auto-staging pass runs before the claim in the reconcile-then-claim loop; a dedicated guarantee that the review is staged atomically before the first claim attempt (rather than via the floor holding the claim in the interim) remains open.
- **intent detection across a whole objective text, not only sentence-initial verbs**: `requiresImplementation` currently recognizes a mutation intent only as a sentence-initial verb plus a handful of polite forms, so "we would need to change the deploy template" classifies false while "Change the deploy template" classifies true; widening it to text-wide/indirect intent is deliberately open because a looser detector converts descriptive prose into implementation ceremony (`delivery_policy.implementation_required`) and plan-review theater, and the current workaround of letting an investigation category imply only `explore_required` means such an objective can still reach an implement with zero gates other than this floor;
- **an explore floor for write-bearing collections**: the plan-review floor guarantees a review decision exists, but there is no comparable artifact guarantee that repository exploration happened, so a write task in a collection whose `explore_required` also classified false proceeds on whatever discovery the coordinator chose to request; the same claim-time treatment (release on a completed `explore`, auto-stage when none exists, record it as its own event) is deferred rather than bundled here.

### Deferred from the acceptance candidate-scoping fix

`praector collection accept` blocked a fully reviewed Collection (`COL-4e0f7105f0`) whose independent review and plan review had both passed: acceptance recomputes the diff-derived configuration-knob candidates from the final `base...integration` diff and required **every** historical passing review to name them, so a candidate first introduced by a later revision retroactively invalidated the earlier generations' enumerations. Completed results are immutable, so a `collection revise` cannot clear it either — any revised Collection would become permanently un-acceptable. Landed now: derived-candidate accounting is asserted against the governing enumeration (the newest passing `review`, whose scope is the integrated state the candidate list describes), sibling-site rules remain per-review, and the documented legacy gate-traceability exception is evaluated before candidate accounting in the missing-enumeration branch so that waiver is actually reachable. Deliberately not done:

- **per-review diff scoping**: "newest passing review" is a proxy for "whoever enumerated the integrated state". The rigorous form derives each review's candidate list from the diff that review actually covered, resolvable today through `verifies` lineage, which would also stop a candidate from an older generation being dispositioned `not-introduced` by a newer review that never looked at it;
- **event-name constants as false-positive candidates**: the derivation heuristic treats an uppercase setting-like literal as a knob, so an event-type constant touched by a diff (in the incident: `PLANNING_POLICY_ENFORCED`, whose emit was merely wrapped in a conditional) becomes a mandatory candidate. The exemption list is still only git's own flags and well-known environment names; an event/constant exemption class plus a corpus fixture so the heuristic's false-positive rate is measured rather than argued is deferred, as is any change to what counts as a `setting-like key`;
- **surfacing acceptance-only validator surprises earlier**: the acceptance validators were first exercised when the operator ran `accept`, after orchestration, independent review, and plan review had all reported success. **Landed (observability half)**: `Scheduler.observeAcceptanceReadiness` runs the same read-only acceptance decision predicate the accept path uses (the shared pure `acceptanceBlockReason`, not a forked validator) over `COMPLETE` Collections each daemon pass and records one deduplicated `ACCEPTANCE_READINESS_WOULD_BLOCK` event naming the first would-block reason, so a Collection that cannot be accepted is visible before delivery is attempted. It is observability only — it never gates, blocks, auto-accepts, or mutates status/revisions, and it adds no Git fast-forward probe (the fast-forward decision stays the accept-time `AcceptancePlan`'s). Still deferred: a first-class waiver command instead of `praector decision add`;
- **whether `plan_review` should carry an impact enumeration at all**: at acceptance the candidate rule is `review`-only while directive traceability covers both profiles, and no `plan_review`/`critic`/`coordinator` prompt mentions `impact_enumeration`. Whether a plan-review result should ever enumerate sibling effects, or whether that responsibility belongs solely to implementation review, is an unresolved contract question rather than a bug.

### Deferred from the events fail-closed read surface

Making `praector events` reject unresolvable scope ids deliberately stopped short of the same defect class elsewhere:

- `--type` registry validation: there is no registry of known `event_type` values today and the set is open-ended, so filtering on a misspelled type still returns an empty page. Inventing a registry is a new maintenance invariant rather than a fix to this defect class; a machine-proof of event-type naming is likewise out of scope;
- an unbounded `--type`-only filter is still not project-scoped: with no `--project`/`--collection`/`TARGET` it scans across projects (bounded only by `--limit`) instead of being confined to the ambient project the way the other read surfaces are;
- `praector memory list` keeps the identical contradictory-pair silence (`Service.MemoryList` passes the raw `--collection` value alongside the resolved project id, so a mismatched project/collection pair yields an empty list rather than an error). It is the same fix shape as the events pair check and is worth doing as its own change;
- a `T-*` target is not cross-checked against a simultaneously supplied `--project`/`--collection` (task-to-collection membership pairing), which is a separate semantic question from resolving the ids themselves.

## 4. MCP interface

MCP is a first-class Praector interface for coding agents and human-facing agents. It must expose the same durable **domain operations** as the CLI rather than invoking CLI subprocesses or maintaining a second orchestration implementation. The normal user experience should be that a human talks to an MCP-capable agent, and that agent can inspect and operate Praector with the same authority/policy boundaries as an equivalent CLI caller.

**Status:** the local loopback listener is live, and the CLI/MCP surface is now
commandHelp-driven so every command maps to exactly one MCP tool or resource —
command/surface coverage parity (the surfaces cannot drift in coverage), not
unrestricted behavioral parity. Read-only tools and pass-through queue writes are
always exposed, and privileged write tools (explicit-root project
`init`/registration, `collection pr`/`accept` (which only run the durable
validation or return the plan), and `collection cleanup` (which performs real
worktree/branch removal) — none of which themselves push, merge, or finalize
acceptance into the base branch) sit behind a separate,
default-off `privileged` opt-in. A separate, default-off `allow_external` opt-in
now lets the listener bind a **non-loopback** address for host-based agents (e.g.
Docker containers reaching the host via `host.docker.internal`); a non-loopback bind
now **requires a shared static bearer token** (`[mcp] token` / `PRAECTOR_MCP_TOKEN`) and
refuses to start without one, and the token gates every request (tool calls, list
surfaces, and the SSE `GET` alike) with a constant-time `Authorization: Bearer` check
before dispatch — **transport authentication only**, not OAuth 2.1 conformance and not
authorization (it bypasses no review/acceptance/privileged gate). `allow_external`
still only relaxes the authority gate to a CSRF/DNS-rebinding-shaped Origin check on top
of the token gate, prints a loud startup warning, and is orthogonal to the deferred
2026-07-28 transport-shape redesign. A loopback bind without a token is unchanged (no
authentication added). A full remote boundary with proper authentication (OAuth 2.1
authorization-server flow), TLS, and per-caller authorization remains deferred roadmap
work. The remaining work below (authenticated remote transport, richer escalation
integration) stays on the roadmap.

### Shared service/operation layer

- Extract command-independent typed domain/service operations from CLI handlers.
- Make CLI and MCP thin adapters over those same operations.
- Maintain one operation registry describing name, input/output schema, mutability, authority class, help text, and audit requirements where practical.
- Add parity tests so a new operator-visible domain capability cannot silently appear in only one interface.
- Define parity semantically rather than literally: process/bootstrap commands such as starting the daemon do not become self-referential MCP tools, but their underlying inspectable/configurable domain behavior should remain available when meaningful.

### Daemon-hosted transport

When MCP is enabled, the running Praector daemon hosts the MCP endpoint. Target the modern stateless MCP model and Streamable HTTP for network clients. Default binding should be loopback-only (`127.0.0.1` / `::1`) so local coding agents can connect without exposing Praector on the LAN. An **unauthenticated** non-loopback bind is already available as an explicit, default-off `allow_external` opt-in for host-based agents (prefer binding the docker bridge IP over `0.0.0.0`, and do not expose it through a public tunnel); a properly authenticated/authorized Remote/LAN/Tailscale/public security mode remains deferred roadmap work. An optional stdio bridge may be useful for clients that insist on spawning a local MCP process, but it should bridge to the same service layer rather than become a second server implementation.

### Server-initiated push: current scope and the deferred migration

Praector's current push surface (`GET /mcp` → SSE `notifications/message`, plus the durable `events` read surface and the `TASK_*`/`COLLECTION_*` status-transition events) targets **MCP 2025-06-18** explicitly, where GET-SSE + `notifications/message` + Last-Event-ID replay is the spec-supported mechanism. This is version scope, not a claim of conformance to the newest revision. The MCP **2026-07-28** revision removes the GET-SSE/Last-Event-ID mechanism in favour of a different model, so adopting it is deferred roadmap work, not current behavior:

- **`subscriptions/listen` + multi-round-trip (MRTR)**: the 2026-07-28 replacement for GET-SSE. When adopted, the durable `events` table + `(created_at, id)` cursor seam built for the current stream is the natural replay substrate; the stream-registry/level/replay state already lives in the wiring layer (`mcp_sse.go`), so a future transport can swap the delivery channel without touching the domain-agnostic `mcp/` core or the store write path.
- **`resources/subscribe` / `notifications/resources/updated` and per-entity resource URIs** (e.g. `praector://collection/COL-*`): deferred. Resources are currently one-per-command namespace and the `commandHelp`→`mcpSurface` 1:1 parity invariant in `mcp_parity_test.go` would break; making per-entity resources is a deliberate documented change, not an incidental one.
- **Server-to-client JSON-RPC requests** (sampling, roots, ping-to-client): intentionally absent; there is no plan to introduce them as part of push.
- **Logging-feature upstream deprecation (SEP-2577)**: the MCP Logging feature, which the current `notifications/message` push surface is built on, is deprecated upstream with a roughly 12-month removal window (recorded alongside the 2026-07-28 transport migration above). When upstream removes it, the same event cursor + `(created_at, id)` seam is the substrate for whatever replaces it; documenting `notifications/message` as long-term-stable would be inaccurate. This entry records the deprecation, not a migration plan.
- **Intermediate 2025-11-25 revision**: the path from 2025-06-18 to 2026-07-28 goes through 2025-11-25. That intermediate revision did **not** remove GET-SSE, Last-Event-ID replay, or the `logging/setLevel` method shape Praector currently targets — it added Origin/Host authority strengthening of the kind Praector already implements as its own fail-closed policy. Naming it here so the migration story is complete: Praector's current wire shape is compatible with the 2025-11-25 revisions too, and the substantive removal is 2026-07-28's.
- **Per-connection `logging/setLevel`**: today the method is an all-streams broadcast (`mcp_sse.go:147-162`) because `mcp.LoggingProvider` carries no session-id/auth/correlation identity and the 2025-06-18 spec leaves the method's scope unspecified. Making it per-connection requires a session-identity seam the protocol layer does not yet have; deferred.
- **Event-type → level promotion**: three currently-emitted event types sit in the default-`debug` bucket despite arguably being planning-relevant signals a default-level subscriber should see — `EXECUTOR_ERROR`, `RECONCILIATION_REQUIRED`, `DEPENDENCY_CYCLE_REJECTED`, and `TASK_CREATED`. Whether promoting each to `info` (or `warning`) is warranted is an open product judgment, not decided here; the current mapping is documented in `docs/OPERATIONS.md`.

### Agent-facing state surface

Use resources for durable inspectable state and tools for parameterized queries/actions. Expose at minimum:

- project/configuration discovery;
- Collection list/show/status/graph and revision/acceptance state;
- Task show/dependencies and role/objective/status;
- attempts, sessions, summarized/tail logs, structured results, evidence, decisions, and review verdicts;
- pull-request delivery metadata;
- daemon/runtime health;
- pending attention/escalation objects once that layer exists.

Stable Praector IDs (`PRJ-*`, `COL-*`, `T-*`, attempts, revisions, decisions, escalations) are the handles agents pass between calls. MCP has no trustworthy equivalent of the CLI caller's current working directory, so project-scoped mutations must resolve context from an explicit registered `PRJ-*` (or from a durable child ID that deterministically identifies its project), never from server process cwd or arbitrary client-supplied filesystem paths. The daemon can therefore serve multiple registered projects under one Praector home without ambiguous write targets.

### Agent-facing actions

Agents with appropriate authority should be able to perform the same durable work a human can initiate through the CLI, including:

- start a new Collection from a natural-language objective;
- revise/retry/supersede work where the equivalent CLI operation exists;
- request specialist Tasks where authorized;
- publish/update PR delivery;
- inspect blocked/failed work and its evidence;
- respond to durable human/exec attention requests when the caller has the required authority;
- perform acceptance/other privileged actions only under an explicit stronger authority scope.

Every MCP mutation must call the same service/domain operation as CLI, emit the same durable events, and pass the same dependency/planning/review/capability/acceptance checks. MCP must never mutate Dolt tables directly.

### Long-running work and MCP Tasks

Praector Collections are already durable asynchronous work. A basic `run` tool can return the new `COL-*` immediately and let clients query status/resources. Where client support makes it useful, integrate the official `io.modelcontextprotocol/tasks` extension so long-running tool calls can return a durable MCP task handle, support polling, and represent mid-flight input requirements. The MCP task is an interface handle; the Praector Collection/Task graph remains the source of truth.

### Human attention through agents

A primary target workflow is:

```text
Human -> coding/general agent -> Praector MCP -> durable Praector graph
                                      |
                                      +-> status / evidence / logs
                                      +-> start or revise work
                                      +-> pending attention
                                              |
Human <- agent presents decision/evidence <----+
Human -> agent records authorized response -> Praector resumes graph
```

This should allow a person to ask an agent “what is Praector doing?”, “start this implementation”, or “what needs my attention?” without opening a shell. Attention responses must still be recorded as durable Praector decisions with responder/authority provenance; conversational prose alone is never approval.

### Authorization and exposure

An unauthenticated non-loopback bind already ships as the explicit, default-off `allow_external` opt-in (safe local default unchanged); a properly authenticated/authorized remote mode remains the goal below.

Before exposing Praector beyond trusted loopback clients:

- define authenticated caller identity and propagate it into audit/event records;
- scope capabilities by project and operation class (`read`, `work`, `delivery`, `accept`, `respond_human`, `respond_exec`);
- separate normal agent authority from human/executive approval authority;
- protect repository logs/results and other potentially sensitive data;
- bound/rate-limit expensive reads and work-creating mutations;
- support explicit remote-server configuration rather than changing the safe local default.

## 5. Human and executive escalation

Praector should remain the delegated command layer, with humans or an executive agent above it for choices that exceed delegated authority.

### Durable escalation model

Add first-class durable states such as:

- `AWAITING_HUMAN`
- `AWAITING_EXEC`

An escalation should be a durable object, not a suspended chat session. It should contain:

- who raised it and from which Collection/Task;
- concise question/decision required;
- why autonomous resolution is unsafe or unauthorized;
- evidence and relevant durable references;
- bounded options/recommendation when useful;
- impact of each choice;
- required authority level;
- final response, responder identity, timestamp, and rationale.

Dependent work remains blocked until the durable response is recorded.

### Operator surfaces

The same escalation should be visible through both CLI and MCP, for example conceptually:

```text
praector escalation pending
praector escalation show ESC-...
praector escalation respond ESC-... --decision ...
```

Exact command names remain a design decision. The key invariant is that CLI and MCP are two interfaces to one durable approval object.

### Executive pathway

MCP makes this especially useful: an executive/human-facing application can subscribe to or query pending escalations, present evidence in a higher-level workflow, record the authorized response, and let Praector resume the blocked graph deterministically.

No worker may infer approval from prose or bypass the durable escalation record.

## 6. Broader control-plane evolution

Later extensions, after the local core and MCP boundary are solid:

- additional agent harnesses behind the existing harness interface;
- remote/distributed workers with durable leasing and ownership;
- multi-repository Projects/workspaces;
- event/schedule/watch triggers that create or wake Collections;
- richer memory/search while keeping durable source-of-truth boundaries clear;
- multi-user identity, RBAC, and approval policy;
- web/desktop operator UI over the same CLI/MCP/domain model;
- GitHub issue/project synchronization without making GitHub the orchestration database;
- policy-defined authority tiers for autonomous, human, and executive actions.

## Guiding rule

Praector starts from a clean public namespace: new features should extend the canonical `praector` / `.praector` / `PRAECTOR_*` surface rather than carrying transitional aliases.

New interfaces and automation must extend Praector's deterministic boundaries, not weaken them. Durable task identity, append-only attempt evidence, explicit dependencies, capability separation, independent review, crash recovery, and explicit acceptance remain the foundation as the system grows.
