package praector

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeDecoyDolt drops an executable "dolt" (or dolt.exe on windows) into
// dir/bin and returns its absolute path. It is a marker script, not a real
// binary: resolution tests only assert the PATH NewStore/Init resolve to, never
// that the marker runs.
func writeDecoyDolt(t *testing.T, dir string) string {
	t.Helper()
	name := "dolt"
	if runtime.GOOS == "windows" {
		name = "dolt.exe"
	}
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(bin, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// emptyPATH points PATH at an empty directory so exec.LookPath("dolt") fails,
// isolating the override and bundled candidates from the developer's PATH.
func emptyPATH(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

// TestResolveDoltPrecedenceMatrix is the durable precedence oracle required by
// the bundling contract: override > bundled > PATH, and a none-found error that
// enumerates every attempted source. Every case is exercised through NewStore
// (the resolved s.Dolt field is what every store subprocess later runs), not
// only through the helper, so a regression at the store seam cannot slip by.
func TestResolveDoltPrecedenceMatrix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("decoy marker scripts rely on a POSIX shebang; Windows resolution is compile-checked")
	}

	t.Run("PATH only", func(t *testing.T) {
		t.Setenv("PRAECTOR_DOLT", "")
		home := t.TempDir() // no bin/dolt -> bundled probe inert
		fake := filepath.Join(t.TempDir(), "dolt")
		if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", filepath.Dir(fake)+string(os.PathListSeparator)+t.TempDir())
		// Neutralize the next-to-exe candidate so only PATH can win.
		restore := selfExeDir
		selfExeDir = func() string { return t.TempDir() }
		defer func() { selfExeDir = restore }()

		s, err := NewStore(GlobalConfig{Home: home})
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if s.Dolt != fake {
			t.Fatalf("resolved %q, want PATH %q", s.Dolt, fake)
		}
	})

	t.Run("bundled home only", func(t *testing.T) {
		t.Setenv("PRAECTOR_DOLT", "")
		emptyPATH(t)
		home := t.TempDir()
		want := writeDecoyDolt(t, home)
		restore := selfExeDir
		selfExeDir = func() string { return t.TempDir() }
		defer func() { selfExeDir = restore }()

		s, err := NewStore(GlobalConfig{Home: home})
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if s.Dolt != want {
			t.Fatalf("resolved %q, want bundled-home %q", s.Dolt, want)
		}
	})

	t.Run("bundled next-to-executable only", func(t *testing.T) {
		t.Setenv("PRAECTOR_DOLT", "")
		emptyPATH(t)
		home := t.TempDir() // no bin/dolt here
		exeDir := t.TempDir()
		want := writeDecoyDolt(t, exeDir)
		restore := selfExeDir
		selfExeDir = func() string { return exeDir }
		defer func() { selfExeDir = restore }()

		s, err := NewStore(GlobalConfig{Home: home})
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if s.Dolt != want {
			t.Fatalf("resolved %q, want next-to-exe %q", s.Dolt, want)
		}
	})

	t.Run("override wins over bundled and PATH", func(t *testing.T) {
		emptyPATH(t)
		home := t.TempDir()
		writeDecoyDolt(t, home) // bundled decoy must lose to the override
		fakePath := filepath.Join(t.TempDir(), "dolt")
		if err := os.WriteFile(fakePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", filepath.Dir(fakePath))
		override := writeDecoyDolt(t, t.TempDir())
		t.Setenv("PRAECTOR_DOLT", override)

		s, err := NewStore(GlobalConfig{Home: home})
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if s.Dolt != override {
			t.Fatalf("resolved %q, want override %q", s.Dolt, override)
		}
	})

	t.Run("none resolves to error enumerating sources", func(t *testing.T) {
		t.Setenv("PRAECTOR_DOLT", "")
		emptyPATH(t)
		home := t.TempDir()
		restore := selfExeDir
		selfExeDir = func() string { return t.TempDir() }
		defer func() { selfExeDir = restore }()

		_, err := NewStore(GlobalConfig{Home: home})
		if err == nil {
			t.Fatal("expected a not-found error when no source resolves dolt")
		}
		msg := err.Error()
		for _, want := range []string{"PRAECTOR_DOLT", "bundled", "PATH"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("not-found error %q missing attempted source %q", msg, want)
			}
		}
	})
}

// gitPATHNoDolt points PATH at git's own directory plus an empty dir, so the
// real git stays resolvable while exec.LookPath("dolt") fails (dolt lives
// elsewhere). It reports whether dolt really became unreachable via PATH, so a
// host that keeps dolt beside git can skip the PATH-negative assertions.
func gitPATHNoDolt(t *testing.T) bool {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git unavailable for the Init gate test: %v", err)
	}
	t.Setenv("PATH", filepath.Dir(gitPath)+string(os.PathListSeparator)+t.TempDir())
	_, doltErr := exec.LookPath("dolt")
	return doltErr != nil
}

// TestInitDoltGateUsesResolver proves the Service.Init gate routes through the
// resolver at the durable level: with only a bundled dolt present (and no PATH
// dolt), Init clears the dolt gate and fails later at the git work-tree check (a
// non-git root), NOT at a dolt not-found; with no dolt from any source it fails
// on the dolt gate. No repository is written: the git check aborts newStore().
func TestInitDoltGateUsesResolver(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("decoy marker scripts rely on a POSIX shebang; Windows resolution is compile-checked")
	}
	nonGitRoot := t.TempDir()
	doltHidden := gitPATHNoDolt(t) // keeps git reachable, removes PATH dolt
	t.Setenv("PRAECTOR_DOLT", "")

	t.Run("bundled dolt clears the gate", func(t *testing.T) {
		home := t.TempDir()
		writeDecoyDolt(t, home)
		_, err := (&Service{cfg: GlobalConfig{Home: home}}).Init(context.Background(), InitInput{Root: nonGitRoot})
		if err == nil {
			t.Fatal("expected the git work-tree check to fail")
		}
		if strings.Contains(err.Error(), "dolt executable not found") {
			t.Fatalf("Init rejected a resolvable bundled dolt: %v", err)
		}
	})

	t.Run("no dolt fails the gate", func(t *testing.T) {
		if !doltHidden {
			t.Skip("PATH dolt shares git's directory on this host; NewStore matrix test still covers the none->error path")
		}
		home := t.TempDir() // empty -> no bundled dolt
		_, err := (&Service{cfg: GlobalConfig{Home: home}}).Init(context.Background(), InitInput{Root: nonGitRoot})
		if err == nil || !strings.Contains(err.Error(), "dolt executable not found") {
			t.Fatalf("expected a dolt not-found error from the Init gate, got %v", err)
		}
	})
}
