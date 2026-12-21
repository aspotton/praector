package praector

// Tests for the only-if-unset DOLT_DISABLE_EVENT_FLUSH bootstrap added for GitHub issue #12.
// All tests are network-free and docker-free. The worker container has no `make`/`docker`,
// so they are run directly via `go test ./internal/praector/ -run TestDoltEventFlush`.
// Every env-touching test uses t.Setenv so the helper's process-global os.Setenv cannot
// leak into sibling tests in the shared package binary.

import (
	"context"
	"os"
	"strings"
	"testing"
)

// clearDoltEventFlush makes the key absent for the duration of the test while still
// registering t.Setenv's restore of whatever the ambient value was before this test ran.
func clearDoltEventFlush(t *testing.T) {
	t.Helper()
	t.Setenv(doltDisableEventFlushEnv, "sentinel-untouched")
	if err := os.Unsetenv(doltDisableEventFlushEnv); err != nil {
		t.Fatalf("unset %s: %v", doltDisableEventFlushEnv, err)
	}
}

// (a) with the key absent, the helper makes it present with value "1".
func TestDoltEventFlushSetsWhenAbsent(t *testing.T) {
	clearDoltEventFlush(t)
	EnsureDoltEventFlushSuppressed()
	got, ok := os.LookupEnv(doltDisableEventFlushEnv)
	if !ok {
		t.Fatalf("expected %s present after helper", doltDisableEventFlushEnv)
	}
	if got != "1" {
		t.Fatalf("expected value \"1\", got %q", got)
	}
}

// (b) an already-present non-empty value is left byte-identical (never overwritten).
func TestDoltEventFlushPreservesNonEmpty(t *testing.T) {
	t.Setenv(doltDisableEventFlushEnv, "0")
	EnsureDoltEventFlushSuppressed()
	got, ok := os.LookupEnv(doltDisableEventFlushEnv)
	if !ok || got != "0" {
		t.Fatalf("operator value must be preserved, got (%q,%v)", got, ok)
	}
}

// (c) an already-present EMPTY value counts as present (Dolt triggers on presence, not
// value) and is left byte-identical, never overwritten to "1".
func TestDoltEventFlushPreservesEmptyString(t *testing.T) {
	t.Setenv(doltDisableEventFlushEnv, "")
	EnsureDoltEventFlushSuppressed()
	got, ok := os.LookupEnv(doltDisableEventFlushEnv)
	if !ok {
		t.Fatalf("empty-string value must be treated as present, not overwritten")
	}
	if got != "" {
		t.Fatalf("empty-string value must be left byte-identical, got %q", got)
	}
}

// (d) a launched child sees the key through the REAL nil-env-map path: Run is called with
// env==nil, so cmd.Env is never assigned and the child inherits this process's environment
// at exec (the same route Store.run uses for every dolt query). This proves inheritance,
// not a contrived explicit-env call.
func TestDoltEventFlushChildInheritsViaNilEnvMap(t *testing.T) {
	clearDoltEventFlush(t)
	EnsureDoltEventFlushSuppressed()

	sh, err := RequireBinary("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	// env==nil => Run leaves cmd.Env unset => child inherits os.Environ(), which now
	// contains the key set by the helper above.
	res, err := Run(context.Background(), []string{sh, "-c", `printf '%s' "$` + doltDisableEventFlushEnv + `"`}, "", nil, "", true)
	if err != nil {
		t.Fatalf("child run failed: %v (stderr=%s)", err, res.Stderr)
	}
	if strings.TrimSpace(res.Stdout) != "1" {
		t.Fatalf("child env must contain %s=1 via nil-env-map inheritance, got %q", doltDisableEventFlushEnv, res.Stdout)
	}
}
