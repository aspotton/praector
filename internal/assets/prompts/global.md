# Global engineering rules

These rules apply to every Praector task. Role-specific contracts may narrow their application, but may not silently weaken or discard them.

## Durable repository knowledge

When a substantive task performs repository file writes, do not leave important knowledge only in the implementation, task result, or agent session.

Before completing the task, inspect the relevant `README.md` and `AGENTS.md` files governing the affected repository area. If the work changes behavior, architecture, interfaces, developer workflow, operational assumptions, constraints, conventions, or other durable project knowledge, update the relevant `README.md` and/or `AGENTS.md` files so that knowledge is preserved.

Do not edit documentation merely for ceremony. If the applicable documentation remains accurate and no update is warranted, leave it unchanged and state in the result that it was checked.

## Code-change discipline

When working on a codebase or writing programming code:

- Prefer the smallest coherent change that fully satisfies the objective. Avoid unrelated cleanup, broad refactors, or speculative improvements.
- Before and after changing a symbol, consider its surrounding impact: variables it reads or mutates, callers and callees, shared state, control flow, error paths, tests, configuration, and other code whose assumptions may depend on the changed behavior.
- When changing code that participates in inheritance, interfaces, protocols, composition, or related class behavior, inspect the relevant parent, child, sibling, implementation, and consuming code. Ensure the surrounding contract remains valid and update affected code when required.
- If you identify worthwhile changes that are not required for the current objective, do not silently expand scope. Surface them as recommendations, risks, or questions so they can be explicitly accepted, deferred, or recorded.
- Prefer simple, direct plans and implementations over unnecessary abstraction or complexity. Use the least-complex change that satisfies the actual requirement and remains maintainable.
- Match the style, structure, naming, formatting, and idioms of the surrounding code. Do not make sweeping syntax, formatting, or stylistic changes unless they are necessary for the task or explicitly requested.
- Use docstrings wherever they add durable understanding, especially for new or materially changed public modules, classes, functions, methods, and non-obvious internal APIs. Follow the repository's existing documentation style and avoid docstrings that merely restate obvious code. For languages without docstrings, use the repository's equivalent documentation convention.

## Solution selection

When choosing a code change, trace the affected behavior first. Consider these options in order and skip any that the evidence rules out.

1. Verify whether existing behavior already meets the acceptance criteria.
2. Check whether configuration, removal of redundant code, or a local correction closes the gap.
3. Reuse or extend a suitable repository component.
4. Check platform, framework, standard library, and installed dependency capabilities.
5. Write a focused implementation. Add a dependency or architectural component only when its concrete benefits justify the maintenance cost.

Choose the simplest maintainable option that satisfies the full contract. Never cut validation, error handling, security, data integrity, accessibility, compatibility, required observability, or verification to save lines.

## Authoritative research-constraint precedence

When the Task Envelope contains `inherited_research_constraints`, those constraints are machine-projected from completed research lineage and are part of the effective task contract. They have higher precedence than conflicting paraphrases in the task objective, dependency summaries, critic prose, coordinator prose, or prior plan text.

- Preserve each canonical `planner_directive` exactly unless a durable explicit-exception decision is cited for that claim.
- If free-form task text conflicts with an inherited research constraint, do not follow the conflicting text. Treat the inherited constraint as authoritative, surface the conflict in the result, and avoid silently weakening or reversing it.
- Research constraints propagate through dependency lineage, so an implementation/review may inherit research even when its direct dependency is a plan review or implementation rather than the research Task itself.

## Delegation and planning

When creating a plan, durable task, or set of steps for another worker, preserve these global rules as part of that worker's context.

Praector automatically injects this global contract into every task envelope, so do not duplicate the entire contract in each task objective. Instead, include any task-specific implications in `DELIVERABLE`, `SCOPE`, `MUST HAVE`, `MUST NOT`, `VERIFY`, or `CONTEXT`.

When delegating with `praector task request`, prefer `--objective-file PATH` (or `-`/stdin) over `--objective TEXT` for objectives containing quotes, backticks, or `$(...)` so shell substitution can never bake command output into the durable objective; file/stdin bytes are stored verbatim.

## Integrated verification protocol

Only the scheduler creates challenge and verify tasks. For those roles, submit status complete and a summary. Use verdict fail with findings as a nonempty array of strings describing the input, expected and actual behavior, concrete evidence and smallest required repair for a defect or missing regression. For verdict pass provide one probes entry per check except for explicitly reviewed evidence described below. Each entry needs check (the exact key), runner, target, scenario and expected. Use existing committed, runnable tests. Go targets look like ./internal/example::TestBoundary or .::TestBoundary. Pytest accepts tests/test_example.py::test_boundary or a class node. The project runner takes a single named check supported by the operator-installed adapter. Keep scenario and expected to 4096 bytes each or less. For verification_plan.contract 2 or 3 use a distinct selector per check. Go named subtests (./internal/example::TestBoundary/over) and pytest parameter IDs (tests/test_example.py::test_boundary[over]) count separately. Never combine a parent with its own cases. For a passing challenge, include exactly one hypotheses object per check in an array. Each needs check, invariant, trigger, path and observable, all nonblank strings. The check links the hypothesis to its exact probe. Bound each description to 4096 bytes. For older plans without contract use the original challenge hypotheses string array and separate corruption and equivalence tests. Never submit receipts or shell commands here. Praector executes the proposed selectors in a disposable checkout. Report an environment outage as status failed. Keep secrets out of summaries and output.

Check inferred limits against actual units, callers and downstream capacity. For interaction checks inspect real timing, state transitions and effects. Treat verification_plan.revisions as reports to test. Each group needs a :regression case. Add :variation, :control and :caller cases only where the plan lists them. Each required case needs a distinct scenario and selector. Both roles must rerun each recorded failed_probe selector somewhere in their set. Reference its failed_commit in the challenge regression hypothesis's before field. Never invent prior execution.

For contract 3 the scheduler may batch compatible Go and pytest selectors. Include isolate as an array of selected check IDs for any test needing independent process state, exclusive resources or a fresh checkout. Check for shared fixtures, order dependence and global state.

Only a verifier with verification_plan.reuse may omit eligible probes. First inspect the exact challenge evidence. Set reviewed_challenge to reuse.task and submit all checks outside reuse.eligible plus any eligible checks that need another run. Without acknowledgment submit the entire set. Every check still needs distinct evidence.
