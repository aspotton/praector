# Git workspaces, integration, review, and acceptance

[Documentation index](README.md) · [Architecture](ARCHITECTURE.md) · [Operations](OPERATIONS.md)

Git is Praector's durable store for project-file state. Dolt stores references to Git state and organizational metadata, not a second copy of repository contents.

## Safety objective

The user's original checkout is not an agent workspace.

Given a repository such as:

```text
/home/user/src/my-project
```

Praector-managed mutation occurs under:

```text
$PRAECTOR_HOME/worktrees/<project>/<collection>/...
```

This avoids switching the user's branch or placing uncommitted agent changes in the user's working tree.

## Collection integration branch

Each Collection owns an integration branch:

```text
praector/collections/<collection-id-lowercase>
```

It is created from the Project's configured base branch when the Collection workspace is first prepared. When the project has a reachable remote (and the `base_fetch` capability is enabled — default on, overridable via `PRAECTOR_BASE_FETCH`), this single preparation first runs one bounded, non-interactive `git fetch <remote> <base>` through the workspace layer and then seeds the integration branch from the freshly updated `refs/remotes/<remote>/<base>` instead of the possibly-stale local base branch. This fetch is the only one that ever runs for the Collection: it fires only in the integration-branch-creation path, so once the branch exists an in-flight Collection's base and each Task's durable `base_commit` can never move. A fetch failure warns and continues from the last-known base ref; it never fails or blocks the Collection, and a project with no configured remote is byte-identical to the pre-fetch behavior. See **Base freshness (origin fetch at Collection start)** in `docs/OPERATIONS.md`.

Physical integration worktree:

```text
$PRAECTOR_HOME/worktrees/<project-id>/<collection-id>/integration
```

The Collection branch is the assembled candidate result. It remains separate from `main`/`master` until explicit acceptance.

## Task branches

Write-capable implementation Tasks receive a branch:

```text
praector/tasks/<collection-id-lowercase>/<task-id-lowercase>
```

and worktree:

```text
$PRAECTOR_HOME/worktrees/<project-id>/<collection-id>/<task-id>
```

Read-only profiles receive detached worktrees instead of task branches.

## Workspace modes

Tasks carry a `workspace_mode`.

### `collection`

Start from the current Collection integration branch.

Use for normal Collection-level work that should build on already integrated prerequisites.

### `inherit`

Start from an explicit parent/base checkpoint.

Use when a blocking child must work on the parent's in-progress code before that parent has integrated at Collection level.

### `isolated`

Start from the Project base branch, independent of the current Collection integration state.

Useful for checks that should not inherit unrelated Collection changes.

### `auto`

CLI request mode that lets Praector choose the appropriate durable workspace relationship.

For most runtime delegation, prefer `auto` unless the semantics are explicitly known.

## Task preparation

### Read-only Task

For `coordinator`, `explore`, `critic`, `plan_review`, `research`, `review`, or `advise`:

1. create/reuse detached worktree;
2. select base reference from workspace mode/base commit;
3. hard-reset/clean reused worktree;
4. persist worktree/base/current-head references in Dolt;
5. launch OpenCode with that worktree as `--dir`.

After the run, Git mutation is checked. Unauthorized modifications are rolled back and fail the Task.

### Implementation Task

For `implement`:

1. create/reuse task branch/worktree;
2. base it on the appropriate Collection/base/inherited commit;
3. persist branch/worktree/head references;
4. run the implementation attempt;
5. checkpoint dirty state at attempt boundary;
6. integrate after successful verification.

## Checkpoints

Praector checkpoints implementation work by staging all changes and committing them when the worktree is dirty. New Praector-generated commits use human-readable Task titles as their subjects, while durable provenance stays in the commit body. A typical checkpoint looks like:

```text
Add authenticated GET /admin/secure-ping endpoint

Added the authenticated secure-ping endpoint with regression coverage.

Praector-Collection: COL-...
Praector-Task: T-...
Praector-Attempt: 1
Praector-Operation: attempt-checkpoint
```

Important checkpoint boundaries include:

- attempt completion;
- before blocking delegation;
- retry/recovery boundaries as needed.

Git, not model conversation text, is the durable representation of in-progress code.

## Blocking inherited implementation

The important parent/child case is:

```text
Parent implement Task
      │
      ├── uncommitted/in-progress code
      │
      ├── blocking delegated implement child
      ▼
parent checkpoint commit C
      │
      └──── Child branch starts from C
                  │
                  ▼
             child commits
                  │
                  ▼
        merge into Parent task branch
                  │
                  ▼
fresh Parent attempt resumes with child code
```

The child does **not** merge directly into the Collection branch. It is a contribution to the parent Task's responsibility.

When the parent later completes, the combined parent branch integrates into the Collection branch.

## Collection-level implementation integration

A normal implementation Task merges into the Collection integration worktree using an explicit merge commit with a human-readable subject:

```text
Integrate: Add authenticated GET /admin/secure-ping endpoint
```

The merge commit body carries the implementation summary when available plus `Praector-Collection`, `Praector-Task`, and `Praector-Operation: integration` provenance. Task IDs therefore remain machine-traceable without making `git log --oneline` depend on Praector context.

If integration conflicts, Praector aborts the merge and — before submitting the failed result — makes **exactly one** automatic re-integration attempt: a working-tree-free `git merge-tree --write-tree` probe against a freshly re-read Collection integration HEAD decides the outcome by **process exit code only** (0 clean, 1 conflict, any other code probe-error). On a clean probe it re-invokes the same `--no-ff` merge (with the existing `merge --abort` and post-merge ancestor verification) against the current integration HEAD, emitting an audited `INTEGRATION_RETRY` event; on a persistent conflict or a probe error it keeps the `FAILED` result with conflict detail and requests coordinator attention for graph repair. A probe failure is never read as clean or as conflict. The retry never rebases, cherry-picks, auto-selects an ours/theirs side, or uses `--skip`, so fast-forward-safe acceptance is byte-identical; the existing post-merge `--is-ancestor` containment check remains the documented probe-unavailable fallback (no git version floor is promised). This closes the incident where correct, test-green code failed only on a README-only auto-merge conflict against an already-integrated sibling.

## Independent review workspace

Review Tasks are read-only and normally use a detached worktree representing the integrated Collection candidate.

The reviewer should inspect the actual integrated code, run appropriate checks/tests, and return an explicit `pass`/`fail` verdict. It should not trust the implementer's claims as proof.

Because verification commands themselves can create bytecode, test caches, coverage output, generated files, or other artifacts, read-only workers capture the starting worktree status and must finish with the same status. Prefer non-mutating verification modes or caches outside the worktree where practical. If a check does touch the repository, restore only the incidental changes caused by that check; never erase candidate or pre-existing state to manufacture a clean status.

A reviewer may create an ephemeral tool/test environment outside the repository if necessary, but must not leave modifications in the candidate project worktree.

## The original checkout

The user's original checkout should remain untouched while Praector works.

A useful operational verification is:

```bash
git status
```

on the original checkout while a Collection runs. Implementation changes should instead be visible in the Praector task/Collection worktrees and branches.

## Integrated test checkout

Challenge and verify workers use detached, read-only worktrees at the pinned integration commit. The scheduler runs selected tests in a separate temporary Git clone and cleans it between checks. The original checkout and uncommitted reviewer edits cannot supply test files. Logs live at `$PRAECTOR_HOME/artifacts/<task-id>/attempt-<number>/`. This isolation is for Git state only. See [runner trust and setup](VERIFICATION.md#worker-result-and-runners).

For new verified candidates, PR delivery pushes the attested SHA to the Collection branch. Direct acceptance rechecks evidence before merging the resolved source commit. A new head needs new evidence.

## Pull-request delivery

For GitHub review workflows, a completed candidate should normally be published from the Collection integration branch rather than an individual Task branch:

```bash
praector collection pr COL-...
```

The plan step requires the same acceptance-grade `COMPLETE` state as `collection accept` and persists a `pr_plans` row; the separate [`collection pr deliver`](CLI.md#pull-request-delivery) step pushes the Collection integration branch and creates or reuses a GitHub PR whose head is that branch (FindForHead-first, so retries update the existing open PR). Individual `praector/tasks/...` branches are implementation details and are not the PR boundary.

The deterministic PR body derives its originating-issue reference from the Collection objective. It emits a single `Closes` closing keyword only when exactly one **distinct** `github.com` issue is referenced (a repeated identical URL still counts as one); when several distinct issues appear it lists them all with **no** closing keyword and an explicit "none are auto-closed" note, so merging the PR can never silently close an unrelated issue. Non-`github.com` `/issues/N` URLs are neither referenced nor closed, and trailing sentence punctuation is stripped from any matched link. The base-freshness line rendered into the body is the same one shown on the `collection pr`/`--dry-run` output, the persisted `pr_plans` row, and the `collection accept` output (see **Base freshness** in `docs/OPERATIONS.md`).

PR delivery does not merge or accept the Collection. It records delivery metadata in Dolt while the Collection remains `COMPLETE`. If human review requests a change, use:

```bash
praector collection revise COL-... --reason "Concrete requested correction"
```

After fresh implementation/review returns the Collection to `COMPLETE`, rerun `praector collection pr COL-...` to create a new plan (the old plan token stays consumed) and `praector collection pr deliver <new_plan_id>`; Praector pushes the same integration branch so the open PR updates naturally.

`collection pr --dry-run` previews base/head/title/body without persisting or pushing. A `plan_id` from a real plan step, plus the flags captured into it (`--draft`, `--title`, `--base`, `--remote`), drive the `collection pr deliver` execution; `--open` opens the delivered PR in the browser.

If the PR is eventually merged externally, `praector collection accept COL-...` can still record acceptance using the existing `already-contained` path because the target now contains the exact Collection source commit.

## Acceptance

Collection execution and base-branch acceptance are deliberately separate. Human inspection can reopen completed, unaccepted work before merge:

```bash
praector collection revise COL-... --reason "Concrete acceptance defect"
```

The Collection returns to `RUNNING`; an open revision requires fresh repaired implementation plus a passing independent review before `COMPLETE` is restored. Once a Collection has an acceptance record, it is immutable and follow-up changes belong in a new Collection.


### Preconditions

`praector collection accept` validates that:

- Collection status is `COMPLETE`;
- every completed review has an explicit `pass|fail` verdict;
- every completed implementation is covered by a completed independent passing review; historical failed reviews may remain as durable evidence after a later fresh post-repair review passes;
- the Collection integration branch exists;
- the Collection integration worktree is clean;
- the target branch exists;
- the target branch worktree, if checked out, is clean.

### Preview

```bash
praector collection diff COL-... --stat
praector collection accept COL-... --dry-run
```

### Default: fast-forward-only

```bash
praector collection accept COL-...
```

The target defaults to the Project base branch.

If target is an ancestor of the Collection source, Praector performs:

```text
git merge --ff-only <collection-branch>
```

This is the safe default because no merge decision is being silently invented.

### Diverged target

If the target advanced independently, default acceptance refuses.

After reviewing the divergence, explicitly opt into a merge commit:

```bash
praector collection accept COL-... --no-ff
```

Praector uses a message like:

```text
Accept COL-...: <collection title>
```

If the merge conflicts, Praector aborts it and leaves acceptance unrecorded.

### Acceptance without switching the user's checkout

If the target branch is already checked out in a worktree, Praector uses that worktree after checking it is clean.

If it is not checked out anywhere, Praector creates a temporary acceptance worktree under `$PRAECTOR_HOME/worktrees/...`, performs the merge there, then removes it.

### Idempotency and mutation defense

If the target already contains the exact Collection source commit, acceptance is a no-op from Git's perspective and records/recognizes `already-contained` semantics.

If a Collection was previously accepted but its source branch later points at a different commit, Praector refuses to silently re-accept mutated completed work.

Acceptance records include:

- source branch/commit;
- target branch/target-before commit;
- resulting accepted commit;
- merge mode;
- actor;
- timestamp.

See [STATE_AND_RECOVERY.md](STATE_AND_RECOVERY.md#acceptance-records).

## Cleanup

After acceptance:

```bash
praector collection cleanup COL-...
```

removes Task and integration worktrees.

To also delete merged Praector branches:

```bash
praector collection cleanup COL-... --delete-branches
```

Branch deletion is conservative, and the guard now distinguishes two classes of branch:

- **Task branches are freely cleanable** once the Collection is `COMPLETE`: each is deleted with the non-forcing `git branch -d`, only if its tip is reachable from the mergeable target, regardless of acceptance.
- **The Collection integration branch is the only acceptance-gated branch.** It is deleted only when the Collection has an acceptance record **or** an explicit **discard** record — a live collection-scoped `decisions` row containing the marker `praector:collection-discarded`. Discard is intentionally a non-status durable record, never a new Collection status (adding a status would touch the terminal-state cores, status renderers, and acceptance/cleanup read paths for speculative benefit).
- the accepted/merge target itself is always protected;
- deletion is always merged-only and reachable-from-target; Praector never force-deletes a branch or deletes a remote branch.

Before acceptance, `--force` removes worktrees for a completed Collection but is a **worktree-only** bypass — it never makes collection-branch deletion eligible without acceptance or an explicit discard.

## Pull-request plan/execute handshake

Pull-request publication is split into a durable plan step and an execute step so delivery is auditable and pointer-free:

- `praector collection pr COL-...` validates, builds the deterministic PR copy, and persists a `pr_plans` row pinning the Collection id, head SHA, base, remote, source branch, title, body, and draft flag — then prints the `plan_id`.
- `praector collection pr deliver PLAN_ID --reason TEXT` re-validates against the Collection **named in the plan row**, consumes the plan exactly once (a guarded update under the store lock), pushes the pinned branch, and creates-or-updates the PR **FindForHead-first** so retries update rather than duplicate. It records a `COLLECTION_PR_DELIVERED` event carrying `plan_id`, head SHA, PR URL, and reason.
- The single "review `PASS` on the same head SHA the plan attests" predicate is one named helper shared by both the plan and deliver paths, mechanically = acceptance validation (`ImplementationsMissingPassingReview` empty) AND a live git comparison of the stored `head_sha` to the integration branch's current commit. The stored plan's `gate_verdicts` column is informational; the authoritative gate is the live re-validation at delivery.
- Delivery is push + create/update only: it never merges and never deletes a remote branch, and the `PullRequestProvider` interface is unchanged.

## Inspecting Git state

Useful commands:

```bash
git worktree list

git branch --list 'praector/*'

git log --oneline --decorate praector/collections/<collection-id> -20

git diff <base>...praector/collections/<collection-id>
```

For operator-facing convenience prefer:

```bash
praector collection diff COL-...
praector collection show COL-...
```
