package praector

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Source labels reported by resolveDolt for how the dolt binary was located.
// They are surfaced verbatim by `praector doctor`.
const (
	DoltSourceOverride = "override"
	DoltSourceBundled  = "bundled"
	DoltSourcePATH     = "PATH"
)

// selfExeDir resolves the directory of the running Praector executable,
// following symlinks so a control-shim symlink resolves to the real install
// directory (matching the harness.go installPraectorControlShim precedent). It
// is a package variable so tests can make the next-to-executable bundled
// candidate deterministic without touching the store or the PATH fixtures.
var selfExeDir = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	return filepath.Dir(exe)
}

// resolveDolt locates the dolt executable with a single, named precedence used
// by EVERY dolt resolution surface (NewStore, Service.Init, Service.Doctor, and
// the `praector run` preflight):
//
//  1. an explicit operator override: the PRAECTOR_DOLT environment variable
//     (default unset), accepted as an absolute path or a bare name;
//  2. the bundled release sidecar: g.Home/bin/dolt (the $PRAECTOR_HOME/bin
//     canonical install location) then a bin/dolt sibling of the running
//     executable;
//  3. a PATH lookup via exec.LookPath("dolt").
//
// It returns the resolved absolute path plus the source label. When nothing is
// found it returns an error enumerating every source it attempted.
//
// The bundled candidates are keyed on the already-resolved g.Home, so under
// `go test` (where every store is built from a throwaway t.TempDir() home) they
// are inert and the fake-dolt PATH shim and the empty-PATH assertion keep
// resolving via PATH exactly as before, with zero edits to testdolt_test.go or
// store.go. The next-to-executable candidate resolves to the compiled test
// binary's own directory under `go test`, which has no bin/dolt sibling.
func resolveDolt(g GlobalConfig) (string, string, error) {
	var attempted []string

	// 1. Explicit operator override.
	if ov := strings.TrimSpace(os.Getenv("PRAECTOR_DOLT")); ov != "" {
		if p, err := RequireBinary(ov); err == nil {
			return p, DoltSourceOverride, nil
		}
		attempted = append(attempted, fmt.Sprintf("override PRAECTOR_DOLT=%q not executable", ov))
	} else {
		attempted = append(attempted, "override PRAECTOR_DOLT unset")
	}

	// 2. Bundled release sidecar candidates.
	var bundled []string
	if g.Home != "" {
		bundled = append(bundled, filepath.Join(g.Home, "bin", doltBinName()))
	}
	if dir := selfExeDir(); dir != "" {
		bundled = append(bundled, filepath.Join(dir, "bin", doltBinName()))
	}
	for _, cand := range bundled {
		if isExecutableFile(cand) {
			return cand, DoltSourceBundled, nil
		}
	}
	if len(bundled) > 0 {
		attempted = append(attempted, "bundled "+strings.Join(bundled, ", ")+" not found")
	} else {
		attempted = append(attempted, "bundled candidates not applicable")
	}

	// 3. PATH fallback (kept byte-compatible with the previous RequireBinary path).
	if p, err := exec.LookPath("dolt"); err == nil {
		if abs, aerr := filepath.Abs(p); aerr == nil {
			p = abs
		}
		return p, DoltSourcePATH, nil
	}
	attempted = append(attempted, "PATH")

	return "", "", fmt.Errorf(
		"dolt executable not found (tried %s); set PRAECTOR_DOLT to a dolt binary, install the release bundle so dolt sits in $PRAECTOR_HOME/bin, or add dolt to PATH",
		strings.Join(attempted, " / "),
	)
}

// doltExecutable is the path-only form of resolveDolt used by the surfaces that
// do not report a source label (NewStore, the Init gate, the run preflight).
func doltExecutable(g GlobalConfig) (string, error) {
	p, _, err := resolveDolt(g)
	return p, err
}

func doltBinName() string {
	if runtime.GOOS == "windows" {
		return "dolt.exe"
	}
	return "dolt"
}

func isExecutableFile(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return st.Mode()&0111 != 0
}

// doltVersion runs `dolt version` (the SUBCOMMAND, never --version) against an
// already-resolved dolt binary under a bounded timeout and extracts the version
// from stdout. Upstream appends an old-version warning plus a config-disable
// hint to the SAME stdout stream, so the parser extracts the "dolt version X"
// line rather than matching the whole output, and a warning line never causes a
// hard failure. An unavailable binary or timeout yields an empty string.
func doltVersion(ctx context.Context, doltPath string) string {
	if doltPath == "" {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r, _ := Run(cctx, []string{doltPath, "version"}, "", nil, "", false)
	for _, line := range strings.Split(r.Stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "dolt version"); ok {
			if v := strings.TrimSpace(rest); v != "" {
				return v
			}
		}
	}
	return ""
}
