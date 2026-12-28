package praector

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The result deliberately exceeds a Linux single-argument limit and the
// Windows command line budget. Exercise a multi-statement write and read the
// structured data back, including punctuation that could split a SQL script.
func TestVerificationLargeEvidence(t *testing.T) {
	t.Run("fixture", func(t *testing.T) {
		store, _ := newFakeStore(t)
		// SQLite treats backslashes literally. Test Dolt-specific JSON
		// string escapes on the real engine below.
		checkLargeEvidence(t, store, "caller's input; control response ")
	})
	t.Run("Dolt", func(t *testing.T) {
		if _, err := exec.LookPath("dolt"); err != nil {
			t.Skip("real Dolt unavailable")
		}
		store, err := NewStore(GlobalConfig{Home: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if err = os.MkdirAll(store.StateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err = store.run([]string{store.Dolt, "init", "--name", "Praector Test", "--email", "test@example.org"}, "", true); err != nil {
			t.Fatal(err)
		}
		if err = store.Bootstrap(); err != nil {
			t.Fatal(err)
		}
		checkLargeEvidence(t, store, "caller's input; \"quoted\" value\n")
	})
}

func checkLargeEvidence(t *testing.T, store *Store, input string) {
	t.Helper()
	project, err := store.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	_, task, err := store.createWithVerification(S(project, "id"), "Evidence", "Review many findings", "Plan", "auto")
	if err != nil {
		t.Fatal(err)
	}
	var receipts []Receipt
	for i := 0; i < 80; i++ {
		p := Probe{Check: MakeID("T"), Runner: "go", Target: ".::TestLookup", Scenario: strings.Repeat(input, 60), Expected: "unchanged"}
		receipts = append(receipts, Receipt{Probe: p, Status: "passed"})
	}
	raw := JSONDumps(Row{"receipts": receipts})
	if len(raw) <= 1<<17 {
		t.Fatal("fixture too small")
	}
	where := " WHERE id=" + SQLLiteral(S(task, "id"))
	if err = store.Mutate("UPDATE tasks SET result_json="+SQLLiteral(raw)+where+";UPDATE tasks SET reason='round trip'"+where, "save evidence"); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetTask(S(task, "id"))
	if err != nil {
		t.Fatal(err)
	}
	if S(got, "result_json") != raw || S(got, "reason") != "round trip" {
		t.Fatal("evidence or following statement lost")
	}
}
