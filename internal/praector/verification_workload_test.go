package praector

import (
	"fmt"
	"testing"
)

func TestVerificationWorkScalesWithRisk(t *testing.T) {
	diff := "+++ b/api/labels.go\n@@ -5 +5 @@\n-message = \"Typo\"\n+message = \"Correct\"\n"
	for _, tc := range []struct {
		objective, level, want string
		count                  int
	}{
		{"Fix typo", "auto", "standard", 1},
		{"Fix typo", "strict", "strict", 1},
		{"Add a new option", "standard", "strict", 2},
		{"Change database writes", "auto", "strict", 2},
		{"Fix typo in authorization", "auto", "critical", 2},
		{"Fix error text for concurrent database writes", "auto", "strict", 3},
	} {
		p := verificationPlan(tc.objective, tc.level, []string{"api/labels.go"}, diff, nil)
		if p.Level != tc.want || len(p.Checks) != tc.count {
			t.Errorf("%+v: %+v", tc, p)
		}
	}
	feature := verificationPlan("Add an option", "auto", []string{"cli.go"}, "", nil)
	if feature.Level != "standard" || len(feature.Checks) != 2 || feature.Checks["compatibility"] == "" {
		t.Fatal(feature)
	}
	var directives []any
	for i := 0; i < 20; i++ {
		directives = append(directives, fmt.Sprintf("MUST: verify case %d", i))
	}
	tasks := Rows{{"id": "T-qa", "profile": "critic", "status": TaskComplete, "result": Row{"qa_directives": directives}}}
	p := verificationPlan("Fix typo", "auto", []string{"docs/README.md"}, "", tasks)
	if len(p.Checks) != 21 || p.Level == "basic" {
		t.Fatal("lost mandatory QA", p)
	}
}

func TestVerificationVersionTwoStillDistinct(t *testing.T) {
	p := VerificationPlan{Contract: 2, Level: "standard", Generation: "g", Head: "h", Checks: map[string]string{"a": "one", "b": "two"}}
	task := Row{"profile": "verify", "base_commit": "h", "reason": JSONDumps(p)}
	probes := []Probe{{"a", "go", ".::TestOne", "one", "ok"}, {"b", "go", ".::TestOne", "two", "ok"}}
	r := Row{"verdict": "pass", "probes": probes}
	if _, err := proposedChecks(task, r); err == nil {
		t.Fatal("lost v2 selector requirement")
	}
	probes[1].Target = ".::TestTwo"
	if _, err := proposedChecks(task, r); err != nil {
		t.Fatal(err)
	}
}
