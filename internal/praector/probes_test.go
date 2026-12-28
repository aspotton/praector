package praector

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestVerificationRiskDerivation(t *testing.T) {
	diff := "+++ b/src/db.py\n+ACTIVE_SCAN_LIMIT = 50_000\n+++ b/tests/test_cap.py\n+LIMIT=99"
	p := verificationPlan("Build parity harness", "auto", []string{"src/db.py"}, diff, nil)
	if p.Level != "strict" || p.Checks["reject_change"] == "" || p.Checks["preserve_equivalence"] == "" || !strings.Contains(p.Checks["boundary:50000"], "50001") || p.Checks["boundary:99"] != "" {
		t.Fatal(p)
	}
	for _, cue := range []string{"SQLite3", "SQL", "database", "db"} {
		plan := verificationPlan("Adjust lookup", "auto", []string{"src/search.go"}, "+++ b/src/search.go\n+const RequestLimit = 64\n+import "+cue, nil)
		if plan.Checks["downstream_budget"] == "" {
			t.Fatalf("missed backend from %s", cue)
		}
	}
	for _, tc := range []struct{ obj, lvl, file, want string }{
		{"typo", "auto", "docs/A.md", "basic"}, {"typo", "auto", "api.go", "strict"},
		{"typo", "critical", "x.md", "critical"}, {"authorization", "standard", "x.go", "critical"},
		{"new option", "auto", "x.go", "standard"}, {"migration", "strict", "x.go", "strict"},
	} {
		if got := verificationPlan(tc.obj, tc.lvl, []string{tc.file}, "", nil); got.Level != tc.want {
			t.Fatalf("%+v got %v", tc, got)
		}
	}
}

func TestProbeSelectorAndControls(t *testing.T) {
	a := Probe{"reject_change", "go", "./internal/foo::TestChanged", "mutate field", "mismatch"}
	b := a
	b.Check = "preserve_equivalence"
	p := VerificationPlan{Checks: map[string]string{a.Check: "negative", b.Check: "positive"}}
	if validateChecks(p, []Probe{a, b}) == nil || validateChecks(p, []Probe{a}) == nil {
		t.Fatal("missing or duplicated control")
	}
	b.Target = ".::TestEquivalent"
	if err := validateChecks(p, []Probe{a, b}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"../../foo::TestOne", "-exec=/bin/sh", "./x::TestOne;true", "./...::TestOne", "test.py"} {
		a.Target = target
		if a.valid() {
			t.Fatal(target)
		}
	}
	var buf probeBuffer
	_, _ = buf.ReadFrom(strings.NewReader(strings.Repeat("z", 3<<20)))
	if !buf.overflow || buf.Len() != 2<<20 {
		t.Fatal(buf.Len())
	}
}

func managedProbeFixture(t *testing.T) (*Scheduler, Row, string) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	git("init", "-q")
	for file, body := range map[string]string{
		"go.mod":        "module fixture\n\ngo 1.23\n",
		"check_test.go": "package fixture\nimport \"testing\"\nfunc TestPass(t *testing.T){t.Run(\"one.two\", func(t *testing.T){});t.Run(\"three\",func(t *testing.T){})}\nfunc TestOther(t *testing.T){}\nfunc TestFail(t *testing.T){t.Fatal()}\nfunc TestSkip(t *testing.T){t.Skip()}\n",
		"test_case.py":  "import pytest\ndef test_yes(): pass\n@pytest.mark.parametrize(\"x\", [1, 2])\ndef test_parameter(x): assert x > 0\ndef test_no(): pytest.skip()\ndef test_fail(): assert False\ndef test_setup(unknown_fixture): pass\n",
	} {
		if e := os.WriteFile(filepath.Join(root, file), []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
	}
	git("add", ".")
	git("-c", "user.name=Tester", "-c", "user.email=test@example.org", "commit", "-qm", "fixture")
	cfg := GlobalConfig{Home: t.TempDir()}
	w, e := NewGitWorkspace(nil, cfg)
	if e != nil {
		t.Fatal(e)
	}
	project := Row{"id": "PRJ-x", "root_path": root}
	head, e := w.RefCommit(project, "HEAD")
	if e != nil {
		t.Fatal(e)
	}
	s := Scheduler{Cfg: cfg, Workspace: w}
	if e = os.WriteFile(filepath.Join(root, "check_test.go"), []byte("bad checkout"), 0600); e != nil {
		t.Fatal(e)
	}
	return &s, project, head
}

func TestManagedProbeExecution(t *testing.T) {
	s, project, head := managedProbeFixture(t)
	cfg := s.Cfg
	for i, tc := range []struct{ runner, target, status string }{
		{"go", ".::TestMissing", "unconfirmed"}, {"go", ".::TestSkip", "unconfirmed"}, {"go", ".::TestFail", "failed"}, {"go", ".::TestPass", "passed"},
		{"go", ".::TestPass/one.two", "passed"}, {"go", ".::TestPass/missing", "unconfirmed"},
		{"pytest", "test_case.py::test_parameter[2]", "passed"},
		{"pytest", "test_case.py::test_yes", "passed"}, {"pytest", "test_case.py::test_no", "unconfirmed"},
	} {
		if tc.runner == "pytest" && exec.Command("python3", "-c", "import pytest").Run() != nil {
			t.Log("pytest unavailable")
			continue
		}
		rs, err := s.runProbes(project, Row{"id": "T-probe", "base_commit": head}, Row{"id": "A", "attempt_no": i + 1}, []Probe{{"behavior", tc.runner, tc.target, "case", "expected"}}, nil)
		if len(rs) != 1 || rs[0].Status != tc.status || (err == nil) != (tc.status == "passed") {
			t.Fatalf("%s %+v %v", tc.target, rs, err)
		}
		if _, e := os.Stat(filepath.Join(cfg.ArtifactsDir("T-probe", i+1), rs[0].Artifact)); e != nil {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, _, _, e := executeProbe(ctx, []string{"sleep", "5"}, S(project, "root_path")); e == nil {
		t.Fatal("timeout lost")
	}
}

func TestVerificationPR66RegressionContract(t *testing.T) {
	tasks := Rows{{"id": "T-risk", "profile": "critic", "status": TaskComplete, "result": Row{"qa_directives": []any{"MUST: exercise the optional context"}}}}
	diff := "+++ b/internal/compare.go\n+const ScanLimit = 50_000\n+// legacy limit 80\n+conn = sqlite3.connect(path, timeout=10)\n+query = \"SELECT id FROM records LIMIT 1\"\n+const ParameterLimit = 32766\n+++ b/internal/compare_test.go\n+const testLimit = 17\n"
	p := verificationPlan("Use SQLite for parity with the reference runtime", "auto", []string{"internal/compare.go"}, diff, tasks)
	p.Generation = "example"
	p.Head = "commit"
	for _, k := range []string{"behavior", "downstream_budget", "boundary:50000", "boundary:32766", "reject_change", "preserve_equivalence", "T-risk:qa_directive:0"} {
		if p.Checks[k] == "" {
			t.Fatalf("missing %s: %#v", k, p.Checks)
		}
	}
	if len(p.Checks) != 7 {
		t.Fatal(p.Checks)
	}
	task := Row{"reason": JSONDumps(p), "base_commit": p.Head, "profile": "challenge"}
	var probes []Probe
	for k, v := range p.Checks {
		probes = append(probes, Probe{k, "project", k, v, "expected result"})
	}
	r := Row{"verdict": "pass", "hypotheses": fixtureHypotheses(probes), "probes": probes}
	if _, err := proposedChecks(task, r); err != nil {
		t.Fatal(err)
	}
	for i := range probes {
		r["probes"] = append(append([]Probe{}, probes[:i]...), probes[i+1:]...)
		if _, err := proposedChecks(task, r); err == nil {
			t.Fatal("discharged missing obligation", probes[i].Check)
		}
	}
	r["probes"] = probes
	r["hypotheses"] = true
	if _, err := proposedChecks(task, r); err == nil {
		t.Fatal("empty challenge accepted")
	}
}

func TestVerificationConfigAndOracle(t *testing.T) {
	cfg := testProjectConfig(t.TempDir())
	cfg.VerificationLevel = "critical"
	file, e := WriteProjectMarker(cfg)
	if e != nil {
		t.Fatal(e)
	}
	parsed, e := ReadProjectMarker(file)
	if e != nil {
		t.Fatal(e)
	}
	if got := ProjectConfigFromRow(Row{"config": ProjectConfigJSON(parsed)}); got.VerificationLevel != "critical" {
		t.Fatal(got)
	}
	cfg.VerificationLevel = "unknown"
	if _, e = WriteProjectMarker(cfg); e == nil {
		t.Fatal("unknown level")
	}
	oracle := Row{"kind": "independent_implementation"}
	result := Row{"verdict": "pass", "verification_oracles": []any{oracle}}
	if validateExternalReview(result, true) == nil || ValidateExternalConformanceReviewResult(result) != nil {
		t.Fatal("legacy/explicit conformance mismatch")
	}
	oracle["used"] = true
	if validateExternalReview(result, true) == nil {
		t.Fatal("missing oracle identity")
	}
	oracle["name"] = "reference server"
	if e = validateExternalReview(result, true); e != nil {
		t.Fatal(e)
	}
}
