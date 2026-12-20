package praector

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Part C: the collection-branch cleanup guard. A collection integration branch may be
// deleted only when the collection has been accepted OR carries an explicit discard
// record (a decisions row, never a new status); task branches stay freely cleanable;
// and --force (a worktree-only bypass) must never reach collection-branch deletion
// without acceptance.

func branchExistsT(t *testing.T, repo, branch string) bool {
	t.Helper()
	git, e := RequireBinary("git")
	if e != nil {
		t.Skip("git unavailable")
	}
	r, _ := Run(context.Background(), []string{git, "-C", repo, "show-ref", "--verify", "--quiet", "refs/heads/" + branch}, "", nil, "", false)
	return r.Code == 0
}

// cleanupFixture builds a repo where main is two commits ahead of an integration branch
// and a task branch (both ancestors of main), plus a store collection + task.
func cleanupFixture(t *testing.T) (*GitWorkspace, *Store, Row, Row, string, string, string) {
	t.Helper()
	repo := t.TempDir()
	git, e := RequireBinary("git")
	if e != nil {
		t.Skip("git unavailable")
	}
	if _, e = Run(context.Background(), []string{git, "init", "-b", "main", repo}, "", nil, "", true); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "config", "user.email", "praector@test")
	gitTest(t, repo, "config", "user.name", "Praector Test")
	if e = os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0644); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "first")
	integ := "praector/collections/cleanup-integ"
	taskBr := "praector/tasks/cleanup-task"
	gitTest(t, repo, "branch", integ)
	gitTest(t, repo, "branch", taskBr)
	if e = os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0644); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "second")

	s, cfg := newFakeStore(t)
	project, err := s.RegisterProject(testProjectConfig(repo))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(project, "id"), "Cleanup guard", floorObjective, "Plan")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Mutate("UPDATE collections SET integration_branch="+SQLLiteral(integ)+" WHERE id="+SQLLiteral(S(c, "id")), "fixture integration branch"); err != nil {
		t.Fatal(err)
	}
	task, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(project, "id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Task", Objective: "impl", Reason: "test", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetTaskWorkspace(S(task, "id"), nil, strptr(taskBr), nil, nil); err != nil {
		t.Fatal(err)
	}
	w, err := NewGitWorkspace(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetCollection(S(c, "id"))
	return w, s, project, c, repo, integ, taskBr
}

// No acceptance and no discard: task branch freely cleaned, collection branch preserved.
func TestCleanupRefusesCollectionBranchWithoutAcceptanceOrDiscard(t *testing.T) {
	w, _, project, collection, repo, integ, taskBr := cleanupFixture(t)
	cl, err := w.CleanupCollection(project, collection, true)
	if err != nil {
		t.Fatalf("cleanup must not error; it deletes task branches and skips the gated collection branch: %v", err)
	}
	_ = cl
	if branchExistsT(t, repo, taskBr) {
		t.Fatal("task branches must remain freely cleanable without acceptance")
	}
	if !branchExistsT(t, repo, integ) {
		t.Fatal("the collection branch must be preserved without acceptance or an explicit discard")
	}
}

// An explicit discard record (a decisions row) makes the collection branch cleanup-eligible.
func TestCleanupAllowsCollectionBranchWhenDiscarded(t *testing.T) {
	w, s, project, collection, repo, integ, _ := cleanupFixture(t)
	if _, err := s.AddDecision(S(project, "id"), S(collection, "id"), "", "Collection disposition: "+collectionDiscardToken+" — operator discarded after review", "test discard", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.CleanupCollection(project, collection, true); err != nil {
		t.Fatalf("cleanup under an explicit discard must succeed: %v", err)
	}
	if branchExistsT(t, repo, integ) {
		t.Fatal("an explicitly discarded collection's branch must become cleanup-eligible")
	}
	// And the guard sees no discard on a fresh (different) collection.
	if d, err := s.CollectionExplicitlyDiscarded("COL-does-not-exist"); err != nil || d {
		t.Fatalf("unknown collection must not read as discarded: %v %v", d, err)
	}
}

// A superseded discard record does NOT unlock deletion (only a live record counts).
func TestCleanupDiscardedSupersededDoesNotUnlock(t *testing.T) {
	w, s, project, collection, repo, integ, _ := cleanupFixture(t)
	d1, err := s.AddDecision(S(project, "id"), S(collection, "id"), "", collectionDiscardToken+" first", "superseded", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Mutate("UPDATE decisions SET superseded_by="+SQLLiteral("DEC-x")+" WHERE id="+SQLLiteral(S(d1, "id")), "supersede discard marker"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.CleanupCollection(project, collection, true); err != nil {
		t.Fatal(err)
	}
	if !branchExistsT(t, repo, integ) {
		t.Fatal("a superseded discard record must not unlock collection-branch deletion")
	}
}

// Acceptance is the pre-existing arm: an accepted collection's branch is deleted.
func TestCleanupAllowsCollectionBranchWhenAccepted(t *testing.T) {
	w, s, project, collection, repo, integ, _ := cleanupFixture(t)
	if _, err := s.RecordCollectionAcceptance(S(project, "id"), S(collection, "id"), "main", integ, integ, "deadbeef", "deadbeef", "ff-only", "tester"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.CleanupCollection(project, collection, true); err != nil {
		t.Fatal(err)
	}
	if branchExistsT(t, repo, integ) {
		t.Fatal("an accepted collection's branch must be cleaned")
	}
}

// --force is a worktree-only bypass: it must NOT delete the collection branch without
// acceptance, even though it removes worktrees and freely-cleanable task branches.
func TestCleanupForceDoesNotDeleteUnacceptedCollectionBranch(t *testing.T) {
	w, s, _, collection, repo, integ, taskBr := cleanupFixture(t)
	if err := s.SetCollectionStatus(S(collection, "id"), "COMPLETE", true); err != nil {
		t.Fatal(err)
	}
	// Service-level --force with no acceptance must not error and must preserve the
	// collection branch (the branch guard is independent of --force).
	svc := &Service{store: s, cfg: w.Cfg}
	if _, err := svc.CollectionCleanup(context.Background(), CollectionCleanupInput{CollectionID: S(collection, "id"), DeleteBranches: true, Force: true}); err != nil {
		t.Fatalf("--force cleanup must succeed at the worktree level: %v", err)
	}
	if branchExistsT(t, repo, taskBr) {
		t.Fatal("task branch should be cleaned under --force")
	}
	if !branchExistsT(t, repo, integ) {
		t.Fatal("--force must never delete an unaccepted collection branch")
	}
}

// The documentation-relevant guarantee: collection-branch deletion is gated and the
// guard reads the discard record from durable decisions, not a collection status.
func TestDiscardPredicateReadsDecisionsNotStatus(t *testing.T) {
	s, cfg := newFakeStore(t)
	project, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := s.CreateCollectionWithCoordinator(S(project, "id"), "d", floorObjective, "Plan")
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg
	if d, err := s.CollectionExplicitlyDiscarded(S(c, "id")); err != nil || d {
		t.Fatalf("a plain collection is not discarded, got %v %v", d, err)
	}
	// No new status value is introduced: statuses remain COMPLETE/BLOCKED; discard is a
	// decisions record only. (The collection's status is untouched by the marker.)
	if _, err := s.AddDecision(S(project, "id"), S(c, "id"), "", collectionDiscardToken, "x", nil, nil); err != nil {
		t.Fatal(err)
	}
	cg, _ := s.GetCollection(S(c, "id"))
	if strings.Contains(strings.ToUpper(S(cg, "status")), "DISCARD") {
		t.Fatalf("discard must not be represented as a collection status, got %q", S(cg, "status"))
	}
	if d, err := s.CollectionExplicitlyDiscarded(S(c, "id")); err != nil || !d {
		t.Fatalf("the decisions record must make the collection read as discarded: %v %v", d, err)
	}
}
