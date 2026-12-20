package praector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMCPServerConfigAllowExternalMatrix proves the [mcp] allow_external opt-in is
// default-OFF and follows the same two-knob precedence as privileged: the file key
// sets it, a truthy env override forces it on, a falsey env forces it off, and any
// other env value leaves the file-derived value untouched.
func TestMCPServerConfigAllowExternalMatrix(t *testing.T) {
	cases := []struct {
		name     string
		fileBody string
		envValue string
		want     bool
	}{
		{"default off", "", "", false},
		{"file key sets it", "[mcp]\nallow_external = true\n", "", true},
		{"file key false stays off", "[mcp]\nallow_external = false\n", "", false},
		{"env truthy forces on", "", "1", true},
		{"env override wins over falsey file", "[mcp]\nallow_external = false\n", "true", true},
		{"env falsey forces off over true file", "[mcp]\nallow_external = true\n", "0", false},
		{"env other value leaves file value true", "[mcp]\nallow_external = true\n", "maybe", true},
		{"env other value leaves file value false", "[mcp]\nallow_external = false\n", "maybe", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("PRAECTOR_MCP", "")
			t.Setenv("PRAECTOR_MCP_ALLOW_EXTERNAL", tc.envValue)
			if tc.fileBody != "" {
				if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.fileBody), 0644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := LoadMCPServerConfig(GlobalConfig{Home: home})
			if cfg.AllowExternal != tc.want {
				t.Errorf("AllowExternal = %v, want %v", cfg.AllowExternal, tc.want)
			}
		})
	}
}

// TestMCPServerConfigForeignRefusal pins the fail-closed startup rule: a foreign
// PRAECTOR_MCP bind address with allow_external unset must still refuse to start,
// and the refusal error must name the opt-in so the operator knows how to enable it.
func TestMCPServerConfigForeignRefusal(t *testing.T) {
	s, cfg := newFakeStore(t)
	svc := &Service{store: s, cfg: cfg}
	t.Setenv("PRAECTOR_MCP", "0.0.0.0:9999")
	t.Setenv("PRAECTOR_MCP_ALLOW_EXTERNAL", "")
	_, err := startMCPServer(svc)
	if err == nil {
		t.Fatal("startMCPServer must refuse a foreign addr with allow_external unset")
	}
	if !strings.Contains(err.Error(), "allow_external") || !strings.Contains(err.Error(), "PRAECTOR_MCP_ALLOW_EXTERNAL") {
		t.Fatalf("refusal error must name the opt-in, got: %v", err)
	}
}

// TestMCPServerConfigStartForeignWithFlag proves the explicit opt-in lets the
// listener construct over a non-loopback addr (no process/serve is started here;
// NewLoopbackServer only refuses at construction). A non-loopback bind now ALSO
// requires a shared bearer token, so this sets one.
func TestMCPServerConfigStartForeignWithFlag(t *testing.T) {
	s, cfg := newFakeStore(t)
	svc := &Service{store: s, cfg: cfg}
	t.Setenv("PRAECTOR_MCP", "0.0.0.0:0")
	t.Setenv("PRAECTOR_MCP_ALLOW_EXTERNAL", "1")
	t.Setenv("PRAECTOR_MCP_TOKEN", "shared-secret")
	srv, err := startMCPServer(svc)
	t.Cleanup(func() { svc.store.CloseEventSink() })
	if err != nil {
		t.Fatalf("allow_external=1 + token must permit a non-loopback bind: %v", err)
	}
	if srv.Addr != "0.0.0.0:0" {
		t.Fatalf("unexpected addr %q", srv.Addr)
	}
	srv.Close()
}

// TestMCPServerConfigForeignRefusalNamesToken pins the fail-closed token floor: a
// foreign bind permitted by allow_external but with NO bearer token must still
// refuse at construction, and the error must NAME the PRAECTOR_MCP_TOKEN variable
// (never any value) so the operator knows how to satisfy the requirement.
func TestMCPServerConfigForeignRefusalNamesToken(t *testing.T) {
	s, cfg := newFakeStore(t)
	svc := &Service{store: s, cfg: cfg}
	t.Setenv("PRAECTOR_MCP", "0.0.0.0:9999")
	t.Setenv("PRAECTOR_MCP_ALLOW_EXTERNAL", "1")
	t.Setenv("PRAECTOR_MCP_TOKEN", "")
	_, err := startMCPServer(svc)
	if err == nil {
		t.Fatal("startMCPServer must refuse a foreign bind with allow_external on but no token")
	}
	if !strings.Contains(err.Error(), "PRAECTOR_MCP_TOKEN") {
		t.Fatalf("refusal error must name PRAECTOR_MCP_TOKEN, got: %v", err)
	}
}

// TestMCPServerConfigToken resolves the [mcp] token and the PRAECTOR_MCP_TOKEN
// override with env-wins precedence mirroring the addr posture: a non-empty env
// value wins over the file, and an empty/whitespace env is treated as unset and
// leaves the file-derived token untouched (so it never silently clears a token).
func TestMCPServerConfigToken(t *testing.T) {
	cases := []struct {
		name     string
		fileBody string
		envValue string
		want     string
	}{
		{"default empty", "", "", ""},
		{"file token", "[mcp]\ntoken = \"s3cr3t\"\n", "", "s3cr3t"},
		{"file token whitespace-trimmed", "[mcp]\ntoken = \"  spaced  \"\n", "", "spaced"},
		{"env wins over file token", "[mcp]\ntoken = \"fromfile\"\n", "fromenv", "fromenv"},
		{"env empty leaves file token", "[mcp]\ntoken = \"fromfile\"\n", "", "fromfile"},
		{"env whitespace treated unset leaves file token", "[mcp]\ntoken = \"fromfile\"\n", "   ", "fromfile"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("PRAECTOR_MCP", "")
			t.Setenv("PRAECTOR_MCP_TOKEN", tc.envValue)
			if tc.fileBody != "" {
				if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.fileBody), 0644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := LoadMCPServerConfig(GlobalConfig{Home: home})
			if cfg.Token != tc.want {
				t.Errorf("Token = %q, want %q", cfg.Token, tc.want)
			}
		})
	}
}

// TestMCPServerConfigBannerLoopback proves a tokenless loopback bind prints the
// historical "loopback only" banner line byte-identically, and that a token-set
// loopback bind appends the bearer-required marker without changing the prefix.
func TestMCPServerConfigBannerLoopback(t *testing.T) {
	lines := mcpBannerLines("127.0.0.1:8765", false)
	want := []string{"MCP listener enabled on 127.0.0.1:8765 (loopback only)"}
	if len(lines) != len(want) || lines[0] != want[0] {
		t.Fatalf("tokenless loopback banner must be byte-identical; got %q", lines)
	}
	gated := mcpBannerLines("127.0.0.1:8765", true)
	if len(gated) != 1 || !strings.HasPrefix(gated[0], "MCP listener enabled on 127.0.0.1:8765 (loopback only") || !strings.Contains(gated[0], "token") {
		t.Fatalf("token-set loopback banner must note the token requirement; got %q", gated)
	}
}

// TestMCPServerConfigBannerNonLoopback proves a non-loopback bind prints the
// enabled line plus a loud WARNING that names the reachability, the required
// bearer token (transport auth, NOT authorization), the privileged-off,
// bridge-IP-over-0.0.0.0, and public-tunnel guidance, framed as CSRF/DNS-rebinding
// defense (make smoke never starts the listener, so this Go test is the only cover).
// It must no longer claim the control plane is "UNAUTHENTICATED" now that a token
// is required for such a bind.
func TestMCPServerConfigBannerNonLoopback(t *testing.T) {
	lines := mcpBannerLines("0.0.0.0:8765", true)
	if len(lines) < 2 {
		t.Fatalf("non-loopback banner must add a WARNING line, got %q", lines)
	}
	if lines[0] != "MCP listener enabled on 0.0.0.0:8765" {
		t.Fatalf("unexpected enabled line: %q", lines[0])
	}
	warning := strings.Join(lines, "\n")
	for _, want := range []string{"WARNING", "reachable", "token", "privileged", "bridge", "0.0.0.0", "tunnel", "CSRF", "NOT authorization"} {
		if !strings.Contains(warning, want) {
			t.Errorf("WARNING banner must contain %q; got:\n%s", want, warning)
		}
	}
	if strings.Contains(warning, "UNAUTHENTICATED") {
		t.Errorf("a token-required non-loopback banner must not claim UNAUTHENTICATED; got:\n%s", warning)
	}
}
