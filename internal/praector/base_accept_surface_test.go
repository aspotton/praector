package praector

// R3: base freshness must surface on the acceptance merge-decision output, computed ONCE in
// Service.CollectionAccept and rendered VERBATIM (identical wording) at both the CLI-facing
// field and the MCP accept tool, without changing the merge math or blocking on staleness.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestAcceptanceSurfacesFreshnessReportingOnly(t *testing.T) {
	f := newDeliverFixture(t)

	// The acceptance plan must still be computed identically (reporting-only): capture the
	// merge-truth fields directly from AcceptancePlan and require CollectionAccept to leave
	// them unchanged.
	w, err := NewGitWorkspace(f.store, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	direct, err := w.AcceptancePlan(f.project, f.collection, "main")
	if err != nil {
		t.Fatal(err)
	}
	out, err := f.svc.CollectionAccept(context.Background(), CollectionAcceptInput{CollectionID: S(f.collection, "id"), Target: "main"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"fast_forward", "already_contained", "source_commit", "target_commit"} {
		if S(out.Plan, key) != S(direct, key) {
			t.Fatalf("R3 must not change merge math: %s out=%q direct=%q", key, S(out.Plan, key), S(direct, key))
		}
		if B(out.Plan, key) != B(direct, key) {
			t.Fatalf("R3 must not change merge math (bool): %s", key)
		}
	}

	// A remote-configured project surfaces a non-empty, verbatim freshness line on the accept
	// output (this fixture's origin has no fetched remote-tracking ref -> never-attempted).
	if out.Freshness == "" || !strings.HasPrefix(out.Freshness, "Base freshness: ") {
		t.Fatalf("accept output must carry the shared freshness line verbatim, got %q", out.Freshness)
	}

	// MCP accept tool: the returned text must begin with the mode line and end with the SAME
	// freshness string appended verbatim (one computation, both surfaces identical wording).
	b := &mcpBridge{svc: f.svc, privileged: true}
	args, err := json.Marshal(map[string]any{"collection": S(f.collection, "id"), "target": "main"})
	if err != nil {
		t.Fatal(err)
	}
	res, e := b.CallTool("praector_collection_accept", args)
	if e != nil {
		t.Fatalf("mcp accept call: %v", e)
	}
	txt := res.Content[0].Text
	if !strings.Contains(txt, out.Freshness) {
		t.Fatalf("mcp accept must render the same freshness verbatim:\n%s", txt)
	}
	if !strings.Contains(txt, "No merge was performed.") {
		t.Fatalf("mcp accept must still describe the (non-)merge mode:\n%s", txt)
	}

	// AC3 byte-identity: with no configured remote the accept Freshness is empty and the MCP
	// result is byte-identical to the pre-change (no-append) form.
	gitTest(t, f.repo, "remote", "remove", "origin")
	outNR, err := f.svc.CollectionAccept(context.Background(), CollectionAcceptInput{CollectionID: S(f.collection, "id"), Target: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if outNR.Freshness != "" {
		t.Fatalf("a no-remote accept must render empty freshness (byte-identical), got %q", outNR.Freshness)
	}
	resNR, e := b.CallTool("praector_collection_accept", args)
	if e != nil {
		t.Fatalf("mcp accept (no-remote): %v", e)
	}
	if strings.Contains(resNR.Content[0].Text, "Base freshness:") {
		t.Fatalf("no-remote MCP accept must not append a freshness line:\n%s", resNR.Content[0].Text)
	}
}
