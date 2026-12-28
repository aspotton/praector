package praector

import "testing"

func TestVerificationSQLWriteDetection(t *testing.T) {
	for _, tc := range []struct{ file, line string }{
		{"store.go", `_, err := db.Exec("INSERT INTO jobs(id) VALUES (?)", id)`},
		{"store.go", `_, err := conn.Exec("update jobs set done = true WHERE id=?", id)`},
		{"store.go", `_, err := conn.Exec("DELETE FROM jobs WHERE id=?", id)`},
		{"store.go", `conn.Exec("UPDATE jobs " + "SET done=?", done)`},
		{"store.go", `conn.Exec("-- comment\nDELETE FROM jobs WHERE id=?", id)`},
		{"store.go", "UPDATE jobs SET done = true WHERE id=?"},
		{"store.py", `cursor.execute("UPDATE jobs " "SET done = 1")`},
		{"store.go", "const stage = `INSERT INTO jobs\n+ (id) VALUES (?)`"},
		{"store.go", "err := conn.QueryRowContext(ctx, `UPDATE jobs\n+ SET status='preparing' RETURNING id`)"},
		{"store.go", "const q = `\n+-- select the target\n+WITH batch AS (SELECT id FROM queue)\n+ DELETE FROM jobs WHERE id IN (SELECT id FROM batch)\n+`"},
		{"store.go", `tx.ExecContext(ctx, "UPDATE \"jobs\" SET status=?", state)`},
		{"store.py", `conn.execute("INSERT OR IGNORE INTO memory_sources(id) VALUES (?)", args)`},
		{"store.py", `q = 'REPLACE INTO requests VALUES (?)'`},
		{"store.py", "cursor.execute(\"\"\"\n+ /* edit */ UPDATE main.jobs AS j\n+ SET status = ? WHERE id = ?\n+ \"\"\", params)"},
		{"store.py", `cursor.execute('SELECT 1; DELETE FROM logs')`},
		{"store.sql", "UPDATE jobs\n+ SET done=true WHERE id=3;"},
	} {
		p := verificationPlan("Save completed jobs", "auto", []string{tc.file}, "+++ b/"+tc.file+"\n@@ -0,0 +1,4 @@\n+"+tc.line+"\n", nil)
		if p.Level != "strict" || p.Checks["persistence"] == "" || len(p.Checks) != 2 {
			t.Errorf("missed or overclassified %s: %+v", tc.line, p)
		}
	}
}

func TestVerificationSQLWriteControls(t *testing.T) {
	for _, tc := range []struct{ file, line string }{
		{"store.go", `db.Query("SELECT id FROM jobs WHERE threshold=500 LIMIT 1 FOR UPDATE")`},
		{"store.go", `db.Query("SELECT 'INSERT INTO jobs VALUES (?)'")`},
		{"store.go", `db.Query("SELECT 1 /* DELETE FROM jobs */")`},
		{"store.go", `message := "Insert into the search box"`},
		{"store.go", `log.Print("UPDATE jobs ", "SET count")`},
		{"store.sql", "-- UPDATE jobs SET done=1;\n+SELECT id FROM jobs WHERE threshold=500"},
		{"store.go", `message := "Please update your settings"`},
		{"store.go", `x := 1 // db.Exec("DELETE FROM jobs")`},
		{"store.go", "/*\n+conn.Exec(\"DELETE FROM jobs\")\n+*/"},
		{"store.py", `# conn.execute("INSERT INTO jobs VALUES (?)")`},
		{"store_test.go", `conn.Exec("DELETE FROM jobs")`},
		{"tests/setup.py", `conn.execute("DELETE FROM jobs")`},
		{"docs/jobs.md", `conn.Exec("DELETE FROM jobs")`},
	} {
		diff := "+++ b/" + tc.file + "\n+" + tc.line + "\n"
		p := verificationPlan("Read jobs", "auto", []string{tc.file}, diff, nil)
		if p.Checks["persistence"] != "" || p.Checks["boundary:500"] != "" {
			t.Errorf("spurious SQL risk for %s: %+v", tc.line, p)
		}
	}
	removed := verificationPlan("Read jobs", "auto", []string{"store.go"}, "+++ b/store.go\n-conn.Exec(\"DELETE FROM jobs\")\n", nil)
	if removed.Checks["persistence"] != "" {
		t.Error("removed SQL triggered a write check")
	}
	const diff = "+++ b/store.go\n+conn.Exec(\"UPDATE jobs SET threshold=500 WHERE id=?\", id)\n"
	for _, tc := range []struct {
		level, want string
		checks      int
	}{{"auto", "strict", 2}, {"critical", "critical", 3}, {"basic", "basic", 0}} {
		p := verificationPlan("Use a transaction with rollback", tc.level, []string{"store.go"}, diff, nil)
		if p.Level != tc.want || len(p.Checks) != tc.checks || (tc.checks > 0 && p.Checks["atomicity"] == "") {
			t.Errorf("unexpected overlap or override: %+v", p)
		}
	}
}
