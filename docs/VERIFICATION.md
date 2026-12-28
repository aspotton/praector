# Integrated verification

[Operations](OPERATIONS.md) · [Worker protocol](AGENT_PROTOCOL.md) · [Recovery](STATE_AND_RECOVERY.md)

New CLI and MCP submissions pin the project's verification setting when the Collection is created. Earlier Collections have no policy row and keep their original completion rules. Research and advice without a completed implementation do not need a verification Task.

## What runs

Set the level in the project's `.praector/project.toml`. Missing settings default to `auto`.

```toml
[verification]
level = "auto"
```

| Setting | Additional work after every implementation has independent passing review |
| --- | --- |
| `auto` | Basic for documentation-only changes without mandatory QA or revision findings. Otherwise start at standard and raise the level for detected risks. |
| `basic` | Explicit override for any change. The scheduler records the reviewed commit in a verify Task without invoking a model or extra tests. |
| `standard` | At least one read-only verify Task proposing an executable behavior test and any required QA checks. Risk cues can raise the level. |
| `strict` | At least one independent challenge followed by verify. The challenger executes every check. The verifier independently reviews the evidence and reruns required or uncertain cases. |
| `critical` | Strict plus a test of a protected invariant, such as denial, recovery after interruption, or unchanged protected state. |

The two model settings `challenge` and `verify` are optional entries under `[models]`. A different model can provide another perspective. Both profiles are scheduler-owned, read-only and have no browser grant. The challenger receives the original objective and checks without completed dependency summaries. The verifier receives the earlier results as well.

```mermaid
flowchart TD
    A["Reviewed implementations and settled graph"] --> B["Pin integration commit and derive checks"]
    B --> C{"Effective level"}
    C -->|Basic| D["Record review-only decision"]
    C -->|Standard| E["Verify integrated behavior"]
    C -->|Strict or critical| F["Bind hypotheses to distinct probes"]
    F -->|Pass| L["Review pinned evidence and select reruns"]
    L --> E
    F -->|Selection or runner error| M["Correct and retry the failed task"]
    E -->|Selection or runner error| M
    F -->|Confirmed failure| G{"Repair budget left?"}
    E -->|Confirmed failure| G
    G -->|Yes| H["Repair and independently review"]
    H --> A
    G -->|No| I["Blocked"]
    E -->|Pass| J["Collection complete"]
    D --> J
    J --> K["Recheck commit at delivery or acceptance"]
```

## Matching work to risk

An ordinary fix starts with one behavior test. A new option or feature without more specific checks also tests existing callers (`compatibility`). A database write requires a fresh read and failed-write check (`persistence`) unless `atomicity` already covers it. Small cosmetic edits under an API path in auto mode can stay standard. Explicit levels, actual risk signals and mandatory QA still apply. The check count follows exposed behaviors. There is no numerical cutoff that can discard a required check.

## Deriving useful checks

Praector examines the objective, changed paths and added production lines. This is a heuristic. It skips documentation, common test and fixture paths and the top-level `parity/*.py` harness for production cues. A test-only change still needs behavior coverage unless the policy is basic. For numeric cues, the objective can use prose such as "limit of 50000". Code additions must assign a named bound. An incidental SQL `LIMIT 1` or connection timeout does not establish a row capacity. The critic and plan reviewer must still trace material assumptions through callers, dependencies and fallback paths. Put a concrete acceptance requirement in a QA directive with a leading `MUST:` or `MUST NOT:` to require its own selector outside basic mode. Each check key appears in `verification_plan.checks`. A single parameterized test can cover several inputs. The required test must already be committed to the candidate.

| Cue | Required check or change in level |
| --- | --- |
| Non-basic candidate | `behavior` exercises a real caller. Each mandatory QA directive adds its own ID. |
| Database, storage, concurrency, API, cache or recovery | At least strict. |
| SQL write or recognized database write | `persistence` verifies a fresh read and rejected write, unless `atomicity` already requires rollback and retry. |
| Recognized positive numeric limit, cap or batch size | `boundary:N` covers N−1, N and N+1. Separate declarations with the same value can add `:2`, `:3` and so on. Use bounded simulations for impractical sizes. |
| Database plus item capacity | `downstream_budget` accounts for fixed arguments, optional context and per-item cost. Force the large-input path. |
| Comparison, parity, fingerprint or validation | Distinct `reject_change` and `preserve_equivalence` selectors exercise both sides of the checker. |
| Concurrency or contested state | `overlap` requires actual overlapping work and a final-state assertion. |
| Transaction or rollback | `atomicity` tests interruption, persistent state and retry. |
| Duplicate or idempotent processing | `deduplication` tests within-batch and across-delivery duplicates with a distinct control. |
| Cache plus freshness cues | `cache_freshness` checks stale publication and eviction against a warmed generation. |
| Restart or recovery plus durable state or workers | `recovery` exercises ownership and replay after partial completion. |
| Provenance or source identity | `provenance` mutates identity or scope while preserving valid content. |
| Disabled or read-only mode plus shared or writable behavior | `mode_isolation` checks the same edge input through different modes. |
| Cancellation or shutdown plus in-flight work | `shutdown` holds the dependency open and checks bounded exit and late writes. |
| Sensitive operations such as authorization, destructive writes or payments | Critical, including `invariant`. |

A single-line integer expression such as `maxResponse = 8 << 20` yields a check at 8,388,608 bytes. Check descriptions include the declaration, location and inferred unit. Bounds support literals, parentheses, addition, subtraction, multiplication, exact division and shifts within a nonnegative signed 64-bit range. Expressions longer than 128 bytes, unknown names, overflow and fractional results are skipped. Heuristic units distinguish bytes, tokens, durations and operation counts from item capacities. Only the latter contribute to database parameter checks. Review inferred units, multiline expressions and runtime limits manually and capture missing obligations with mandatory QA.

Praector recognizes common `INSERT INTO`, `INSERT OR IGNORE`, `REPLACE INTO`, `UPDATE … SET` and `DELETE FROM` statements in added production code. A statement can establish the database risk even when the receiver is simply `conn`. The scanner handles quoted strings, Go raw strings, Python triple quotes and added SQL file lines. It screens out SQL comments and quoted values. Numeric assignments inside a query do not create application capacity checks. A diff may omit a statement’s context. For dynamically constructed SQL, ORM calls or writes hidden behind helpers, give the critic an explicit mandatory QA requirement for persistence.

For example, a public limit of 50,000 rows does not imply that the database accepts that many parameters in a statement. With a fixture limit of 32,766, two fixed parameters and one per row, the effective batch holds 32,764 rows. Add a third fixed parameter and the capacity drops to 32,763. Test both sides of each effective boundary with consistent ordering, full results and forced fallback. Also exercise 49,999, 50,000 and 50,001 at the public interface.

For a database comparison tool, corrupt a stored fingerprint while keeping source fields identical. Assert the exact discrepancy before recomputing anything. Separately change compression or consistently remap IDs without changing relationships and require an equivalent result. A broken link must still fail. These examples illustrate test design. The scheduler checks execution and coverage keys. People and reviewers judge whether the assertions really prove the behavior.

## Revision findings

A completed acceptance revision coordinator contributes its operator reason even after the open revision is satisfied. A failed integrated challenge or verification contributes each finding to the next reviewed candidate. Prior findings carry forward. The explicit `basic` override and Collections without a policy retain their original rules. A regression alone can stay standard. Additional revision cases raise the level to at least strict.

For reliable splitting, write one `Finding:` line or one numbered Markdown heading such as `### 1. Stale result` per finding. Top-level bold bullets also count. Without those markers, a top-level bullet or numbered list supplies the findings. Plain prose is one finding. Keep reproduction steps nested under their finding. This grouping is heuristic. Review the actual `verification_plan.revisions` for mixed formats.

Each group, such as `revision:T-abc:1`, has a source Task and the reported issue. Treat the text as evidence. The scheduler adds `:regression` to every group. High-severity, concurrency, corrupt state, retry and recorded test failures add `:variation`. Rejection, attribution, deduplication and sensitive operations can add `:control`. Shared paths, disabled modes and downstream callers add `:caller`. Check the frozen IDs to see the exact requirements. Severity is inferred from each finding independently.

| Suffix | Evidence |
| --- | --- |
| `:regression` | Original reproducer with a corrected outcome. The challenge hypothesis adds a `before` string citing prior failure evidence or explaining why unavailable. |
| `:variation` | A different trigger selected independently by the challenger. Both roles must run the same variation. The verifier copies its exact probe from `verification_plan.variations`. |
| `:control` | A legitimate neighboring case still succeeds. |
| `:caller` | Another affected entry point, consumer or operating mode with a different path. |

For example, if competing jobs produced duplicates observable by another caller, force an actual overlap with a barrier. Vary the source by placing two duplicates in a single response. Keep distinct records as a positive control, then check what an independent reader observes. Use four separately selectable cases with different scenarios.

When a scheduler receipt recorded a failed selector, both roles must rerun that selector somewhere in the new plan. Cite the recorded `failed_commit` in `before`. Inspect historical evidence from older runners, which could attribute a build failure to a selector. Where no failed receipt exists, `before` is reviewer evidence, never a machine-confirmed historical run. The scheduler runs only the candidate. If review establishes that the candidate lacks required coverage, report that finding explicitly. A misspelled test name alone cannot establish a coverage defect.

## Selective verification

The scheduler freezes `verification_plan.reuse` only when the independent challenger supplied matching evidence. The verifier sees eligible IDs in the envelope and the exact selector and hypothesis inside each challenge receipt. The full plan remains on the Task. The verifier can inspect each named assertion and receipt in completed dependencies, set `"reviewed_challenge":"T-..."` to `reuse.task` and omit tests listed under `reuse.eligible`. The verifier can still resubmit any eligible case, or run every check without an acknowledgment. Missing or inadequate coverage requires a failure verdict.

Behavior, protected invariants, mandatory QA, recorded failures, pinned revision variations and sensitive timing or state checks (overlap, shutdown, cache freshness, atomicity, recovery and mode isolation) require fresh verifier execution. New probes and reviewed evidence together must pass the same distinct-selector and revision rules. Standard verification without a challenge always runs its own tests.

The summary shows `verifier_executions` and `reviewed_from_challenge` in passing plans. These count checks, not processes. Receipts belong only to the Task that ran the tests. Acknowledgment never creates a second receipt. The scheduler revalidates the original Task, attempt, receipt digest, check map, generation and commit at completion and delivery. Evidence from another candidate cannot be reused.

## Worker result and runners

A minimal standard verification proposal follows. Add one entry per additional required key. New plans carry `contract: 3`. Frozen contract 2 plans retain the previous four revision cases and independent execution in both roles. Every check needs a distinct selector within each role. One test may cover multiple inputs for the same check. Use independently selectable named cases for different checks. Selecting the parent as well as one of its cases, or repeating a selector under another path spelling, fails validation. Previously frozen plans without a contract field retain their original string hypotheses and selector rules. Each scenario, expected value and hypothesis description is limited to 4,096 bytes.

```json
{
  "status": "complete",
  "verdict": "pass",
  "summary": "The public lookup returns every matching record in order.",
  "probes": [
    {
      "check": "behavior",
      "runner": "go",
      "target": "./internal/search::TestLookupOrder",
      "scenario": "Look up three records with optional context",
      "expected": "All three IDs return in reference order"
    }
  ]
}
```

A passing challenge adds a `hypotheses` array with exactly one entry per check. For the example above, the entry could be

```json
{
  "check": "behavior",
  "invariant": "Optional context preserves result order",
  "trigger": "Context requires splitting the query across batches",
  "path": "search.Lookup through the batched reader",
  "observable": "The public result contains every ID once in reference order"
}
```

The scheduler rejects missing, repeated or unbound claims. It stores the claim with its probe in the private log and receipt. Acceptance and PR delivery recheck that binding. The verifier independently inspects whether each named test actually exercises the trigger and asserts the result. Different names alone cannot establish semantic independence.

| Runner | Target example | Positive signal required in addition to exit zero |
| --- | --- | --- |
| `go` | `.::TestLookup` or `./internal/search::TestLookupOrder/over` | An exact passing test event from uncached `go test -json`. |
| `pytest` | `tests/test_search.py::test_order` or `tests/test_search.py::TestLookup::test_order[over]` | A passing pytest summary for the selected node or its parameterizations. |
| `project` | `lookup-order` | The operator's executable returns exactly `PASS lookup-order` on stdout, ignoring surrounding whitespace. |

For another language or special setup, install an executable at `$PRAECTOR_HOME/verification/<project-id>/run` (`run.exe` on Windows). It receives one identifier as its sole argument and runs in the disposable checkout. Map known identifiers to fixed tests, fail unknown identifiers, check actual selection and results, then print the positive signal only on success. For an executed assertion failure, print exactly `FAIL <identifier>` to stdout and exit 1. Use a different exit or omit the signal for unknown checks and setup errors. Unmarked nonzero exits require a Task retry. Do not evaluate the identifier as shell input. Project identifiers for tests start with an ASCII letter or digit and allow letters, digits, dots, colons, underscores and hyphens up to 128 characters. A worker cannot submit a script or a receipt.

The scheduler runs tests in a temporary local clone detached at the pinned commit. It resets and cleans the checkout before each process. Untracked test files, a checkout-local virtual environment and generated artifacts do not follow the candidate. Put Go and/or Python with pytest on the daemon's PATH as needed. The subprocess environment uses an allowlist and sets `PYTHONPATH=src`. All tests for one proposal share a fresh `task_timeout_seconds` budget. Each output stream is capped at 2 MiB per process. Missing selection, skips, failures, timeouts and excess output cannot pass.

### Batches and isolation

New plans can combine Go names in one package or sibling subtests of one parent. Pytest cases can share a process within a single file. Batches are bounded by count and command length. Each selector needs its own positive signal. Successful members share a log filename and digest while preserving their own receipt, claim and selector. A missing or failing case prevents a passing batch. There is no automatic retry that can turn a failed group into a pass.

Cases in one process share setup and state. List any check IDs that need independent execution in the optional result field `"isolate":["behavior"]`. Keep storage, process-global or order-dependent cases separate when the fixture needs a reset. The scheduler separates project adapters, previously failed selectors, critical invariants, sensitive revision cases and stateful timing checks automatically. Frozen older plans keep per-selector execution.

**Run only trusted repository code.** Tests execute as the daemon user and can access host files and the network. A disposable clone protects the candidate from incidental edits. It provides no OS sandbox. Keep credentials out of test fixtures and output. Use an isolated runner account or container for untrusted work.

## Inspecting and recovering

```bash
praector collection show COL-ID
praector task show T-ID
praector result show T-ID
```

Look for `verification_level` and the derived `verification` summary on the Collection. The Task's result includes the attempt, commit, test selector, exit code, outcome, artifact filename and SHA-256 digest. JSON logs under `$PRAECTOR_HOME/artifacts/<task-id>/attempt-<number>/` contain the command and captured output. PR bodies summarize successful selections. The receipt records the execution at that time. Delivery rechecks durable receipts and Git identity without rerunning tests or reading local logs.

- A reproducible defect or missing regression gets a completed negative verdict. Supply `"verdict":"fail"` and `findings` as a nonempty array of strings describing input, expected output and observed failure. The scheduler starts up to two automatic implementation repairs per Collection, subject to normal request limits. Each needs independent review and new integrated verification. A third failed verdict holds the Collection at `VERIFICATION_FAILED`.
- A runner can trigger a repair only with exit 1 and a matching Go test failure event, pytest `FAILED` summary or explicit project failure signal. A failing Go descendant counts against its selected parent. A package-level failure alone does not.
- Missing or skipped cases, pytest collection and fixture errors, package build failures, timeouts and output limits fail the Task without consuming a repair. Inspect the batch log when the result has no individual failure receipt. Restore the runner or correct the selector on retry. The original verification plan stays pinned and delivery remains blocked until verification passes.
- New completed implementation, review or acceptance revision work and changes to mandatory QA invalidate past evidence. If the integration ref moves outside Praector, delivery refuses the stale SHA. Reconcile the change through reviewed work. Use a revision for a completed, unaccepted Collection.
- Failed gates and relevant operator revisions can write a deduplicated project memory of kind `verification_pattern`. Only fixed guidance is promoted. Detailed findings remain in Collection evidence and revision plans. Future critics receive accepted project memories.
