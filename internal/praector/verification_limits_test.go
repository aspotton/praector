package praector

import (
	"strings"
	"testing"
)

func TestVerificationConstantBounds(t *testing.T) {
	for expr, want := range map[string]int64{"8 << 20": 8388608, "(4 * 1024) * 1_024": 4194304, "(1 << 15) - 2": 32766, "0x20 + 0b11": 35, "256 >> 1": 128, "50_000 / 2": 25000} {
		if n, ok := boundValue(expr); !ok || n != want {
			t.Errorf("%s = %d, %v", expr, n, ok)
		}
	}
	for _, expr := range []string{"0", "3.5", "-2", "8 * dynamic", "3 / 2", "64 / 0", "4 << -1", "8 << 99999999", "1 << 63", "1 + 9223372036854775807", "(1 << 62)*4", "2 - 8", "5.0e6", "64 <<", "call(3)", strings.Repeat("2+", 128) + "1"} {
		if n, ok := boundValue(expr); ok {
			t.Errorf("%q misread as %d", expr, n)
		}
	}
}

func TestVerificationProductionLimits(t *testing.T) {
	diff := "+++ b/internal/config.go\n@@ -0,0 +18,7 @@\n" +
		"+const maxLearningResponse  = 8 << 20\n+const maxEmbeddingResponse = 4 << 20 // limit 8\n" +
		"+x := Options{MaxTokens: 1024, Threshold: 500, Minimum: .25}\n+input := Input{Limit: 12, View: \"all\"}\n" +
		"+var sql = \"SELECT a FROM db WHERE threshold=25 LIMIT 1\"\n+// Cap = 20\n+const limit = 2 * unknown\n" +
		"+++ b/parity/learning.py\n+limit=10\n+max_workers=2\n+limit=5\n" +
		"+++ b/testdata/seed.go\n+const SeedLimit=7\n+++ b/tests/foo.go\n+const MaxRecords=23\n"
	p := verificationPlan("SQLite lookup with a limit of 12", "auto", []string{"internal/config.go", "parity/learning.py"}, diff, nil)
	want := map[string]string{
		"boundary:8388608": "maxLearningResponse at internal/config.go:18 (bytes)",
		"boundary:4194304": "maxEmbeddingResponse at internal/config.go:19 (bytes)",
		"boundary:1024":    "MaxTokens at internal/config.go:20 (tokens)",
		"boundary:12":      "11, 12, 13", "boundary:500": "Threshold",
	}
	n := 0
	for k, v := range p.Checks {
		if !strings.HasPrefix(k, "boundary:") {
			continue
		}
		n++
		if want[k] == "" || !strings.Contains(v, want[k]) {
			t.Errorf("unexpected %s: %s", k, v)
		}
	}
	if n != len(want) || p.Checks["downstream_budget"] == "" || p.Checks["reject_change"] != "" {
		t.Fatal(p)
	}
}

func TestVerificationLimitContext(t *testing.T) {
	for _, path := range []string{"x_test.go", "src/test_utils.py", "lib/testdata/config.go", "tests/spike.py", "tests/authentication/api.go", "ui/table.spec.ts", "docs/api.md", "parity/learning.py", "foo/fixtures/default.py"} {
		p := verificationPlan("adjust example", "auto", []string{path}, "+++ b/"+path+"\n+const MaxBytes = 8 << 20", nil)
		if len(p.Checks) > 1 {
			t.Fatal(path, p)
		}
	}
	p := verificationPlan("SQLite limit 4096 bytes", "auto", nil, "+++ b/server.go\n+MaxPayload := 4096\n+MaxTokens := 4096\n+MaxWorkers := 10", nil)
	if p.Checks["boundary:4096"] == "" || p.Checks["boundary:4096:2"] == "" || p.Checks["downstream_budget"] != "" {
		t.Fatal(p)
	}
	diff := "+++ b/server.go\n+/*\n+const MaxRecords=999\n+*/\n+text := `\n+limit = 42\n+`\n+MaxSize = 1.25\n+minutes := 31\n+const MaxTotal = 5 << width\n-MaxRecords = 444\n+++ b/service.py\n+threshold = 5 // divisor\n+cap = 22.4\n"
	p = verificationPlan("Apply limit of 50,000, threshold 2.5 and cap 4 << width", "auto", nil, diff, nil)
	if len(p.Checks) != 2 || p.Checks["boundary:50000"] == "" {
		t.Fatal(p)
	}
	p = verificationPlan("fix", "auto", nil, "+++ b/query.go\n+exec(\"DROP TABLE old\")", nil)
	if p.Level != "critical" {
		t.Fatal(p)
	}
}

func TestVerificationInteractionChecks(t *testing.T) {
	for key, risk := range map[string]string{
		"overlap": "concurrent writes", "atomicity": "transaction rollback", "cache_freshness": "invalidate warmed cache",
		"recovery": "restart durable jobs", "provenance": "validate source IDs", "deduplication": "duplicate items",
		"mode_isolation": "shared decoder with feature disabled", "shutdown": "shutdown with a blocked worker",
	} {
		p := verificationPlan(risk, "auto", []string{"server.go"}, "", nil)
		if p.Level != "strict" || p.Checks[key] == "" {
			t.Error(key, p)
		}
	}
	if p := verificationPlan("list cache keys", "auto", nil, "", nil); len(p.Checks) != 1 || p.Level != "strict" {
		t.Fatal(p)
	}
	if p := verificationPlan("concurrent transactions", "basic", nil, "", nil); len(p.Checks) != 0 {
		t.Fatal(p)
	}
}
