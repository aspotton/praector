package praector

// R6: the persisted pr_plans record must carry the SAME rendered base-freshness text the
// dry-run print and the PR footer produce, asserted through the real plan write path +
// Store.GetPRPlan read-back (not by construction). Comparison is on outcome label + drift
// counts + line shape, never the humanized ref-age substring (which can tick between calls).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// setRealOrigin rewires the deliver fixture's origin to a local bare seeded from the current
// repo main and (optionally) fetches it so refs/remotes/origin/main exists.
func setRealOrigin(t *testing.T, f *deliverFixture, fetch bool) string {
	t.Helper()
	bare := seedBareFromRepo(t, f.repo)
	gitTest(t, f.repo, "remote", "set-url", "origin", bare)
	gitTest(t, f.repo, "config", "--add", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	if fetch {
		gitTest(t, f.repo, "fetch", "origin", "main")
	}
	return bare
}

func readBackFreshness(t *testing.T, f *deliverFixture) (body string, gv Row) {
	t.Helper()
	out, err := f.svc.CollectionPRPlan(context.Background(), CollectionPRPlanInput{CollectionID: S(f.collection, "id"), Persist: true})
	if err != nil {
		t.Fatalf("CollectionPRPlan: %v", err)
	}
	// The printed body and the persisted row body must be the SAME rendered text.
	if out.Body == "" {
		t.Fatal("plan output body must be non-empty")
	}
	row, err := f.store.GetPRPlan(out.PlanID)
	if err != nil || row == nil {
		t.Fatalf("GetPRPlan read-back failed: row=%v err=%v", row, err)
	}
	if S(row, "body") != out.Body {
		t.Fatalf("persisted body must equal the dry-run print verbatim")
	}
	gv = JSONMap(S(row, "gate_verdicts"))
	// The footer equals the persisted body (BuildPullRequestBody is the single emitter), so the
	// freshness line present in the body is the one the footer carries.
	if !strings.Contains(S(row, "body"), "Base freshness: ") {
		t.Fatalf("persisted body/footer must carry the shared freshness line:\n%s", S(row, "body"))
	}
	return S(row, "body"), gv
}

func TestPRPlanReadBackFreshOutcome(t *testing.T) {
	f := newDeliverFixture(t)
	setRealOrigin(t, f, true) // origin/main == main -> fresh
	body, gv := readBackFreshness(t, f)
	bf, _ := gv["base_freshness"].(map[string]any)
	if bf == nil {
		t.Fatalf("fresh must persist base_freshness; gv=%#v", gv)
	}
	if bf["outcome"] != "fresh" {
		t.Fatalf("persisted outcome want fresh got %#v", bf["outcome"])
	}
	if !strings.Contains(body, "Base freshness: fresh - origin/main") {
		t.Fatalf("body must render fresh shape:\n%s", body)
	}
}

func TestPRPlanReadBackStaleOutcome(t *testing.T) {
	f := newDeliverFixture(t)
	bare := setRealOrigin(t, f, true)
	advanceBareOutBand(t, bare, f.repo)
	gitTest(t, f.repo, "fetch", "origin", "main") // origin/main now ahead of local main
	body, gv := readBackFreshness(t, f)
	bf, _ := gv["base_freshness"].(map[string]any)
	if bf == nil || bf["outcome"] != "stale" {
		t.Fatalf("stale must persist outcome=stale; gv=%#v", gv)
	}
	if ua := toInt(bf["upstream_ahead"]); ua <= 0 {
		t.Fatalf("stale must record a positive drift count, got %v", bf["upstream_ahead"])
	}
	if !strings.Contains(body, "Base freshness: stale - origin/main") || !strings.Contains(body, "upstream +") {
		t.Fatalf("body must render stale shape with drift:\n%s", body)
	}
}

func TestPRPlanReadBackFetchFailedOutcome(t *testing.T) {
	f := newDeliverFixture(t)
	setRealOrigin(t, f, true)
	// A fetch was attempted and failed: record the durable BASE_FETCH_FAILED event the fetch
	// path would emit (the plan path never fetches itself), so the label is an attempted-failed.
	if err := f.store.Event(S(f.project, "id"), S(f.collection, "id"), "", "", "BASE_FETCH_FAILED", Row{"remote": "origin", "base": "main", "exit_code": 128, "error_tail": "connection refused"}); err != nil {
		t.Fatal(err)
	}
	body, gv := readBackFreshness(t, f)
	bf, _ := gv["base_freshness"].(map[string]any)
	if bf == nil || bf["outcome"] != "fetch_failed" {
		t.Fatalf("fetch-failed must persist outcome=fetch_failed; gv=%#v", gv)
	}
	if !strings.Contains(body, "Base freshness: fetch_failed - origin/main fetch did not complete") {
		t.Fatalf("attempted-failed body must claim a failed fetch:\n%s", body)
	}
}

func TestPRPlanReadBackNeverAttemptedOutcome(t *testing.T) {
	f := newDeliverFixture(t)
	setRealOrigin(t, f, false) // origin configured but never fetched: no tracking ref, no event
	body, gv := readBackFreshness(t, f)
	bf, _ := gv["base_freshness"].(map[string]any)
	// R4 durable decision: the persisted OUTCOME label stays fetch_failed (four-label contract),
	// while the rendered body text is truthful never-attempted (claims neither success nor failure).
	if bf == nil || bf["outcome"] != "fetch_failed" {
		t.Fatalf("never-attempted keeps persisted outcome=fetch_failed; gv=%#v", gv)
	}
	if !strings.Contains(body, "fetch not attempted") {
		t.Fatalf("never-attempted body must render the not-attempted text:\n%s", body)
	}
	for _, forbidden := range []string{"did not complete", "succeeded"} {
		if strings.Contains(strings.ToLower(body), forbidden) {
			t.Fatalf("never-attempted body must not claim %q:\n%s", forbidden, body)
		}
	}
}

// R6/AC3: base_freshness is ABSENT from gate_verdicts for no_remote — the single guard that
// the plan write path uses (applyBaseFreshnessVerdict) skips the empty/no_remote outcomes.
func TestPRPlanReadBackNoRemoteAbsent(t *testing.T) {
	for _, oc := range []string{"", "no_remote"} {
		gv := Row{"collection_status": "COMPLETE"}
		applyBaseFreshnessVerdict(gv, BaseFreshness{Outcome: oc})
		if _, ok := gv["base_freshness"]; ok {
			t.Fatalf("outcome %q must not persist base_freshness", oc)
		}
	}
	gv := Row{}
	applyBaseFreshnessVerdict(gv, BaseFreshness{Outcome: "stale", Remote: "origin", Base: "main", UpstreamAhead: 1})
	if _, ok := gv["base_freshness"]; !ok {
		t.Fatal("a stale outcome must persist base_freshness")
	}
	// The plan write path is guarded so a no-remote project never produces a row at all: it
	// refuses before persist (resolvePRRemote errors with zero remotes), so its pr_plans body
	// can never carry a freshness line.
	f := newDeliverFixture(t)
	gitTest(t, f.repo, "remote", "remove", "origin")
	if _, err := f.svc.CollectionPRPlan(context.Background(), CollectionPRPlanInput{CollectionID: S(f.collection, "id"), Persist: true}); err == nil {
		t.Fatal("a no-remote project must refuse the plan write path (resolvePRRemote), not persist a row")
	}
}

// toInt coerces a json.Number/float from a decoded gate_verdicts value to int.
func toInt(v any) int {
	switch n := v.(type) {
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}
