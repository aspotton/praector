package praector

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// conformanceToken is the shared bearer token this seam configures on the live,
// daemon-wired MCP listener (via PRAECTOR_MCP_TOKEN, env-wins over the file) so the
// authoritative official-client oracle is exercised THROUGH the bearer gate, not just
// against an inert tokenless listener.
const conformanceToken = "conformance-oracle-bearer-token"

// TestMCPOfficialClientInteroperability is the AUTHORITATIVE independent
// conformance path: it drives the SAME loopback MCP listener a running daemon
// hosts (startMCPServer, no scheduler/no process launch) from an official MCP
// client — the Inspector CLI (`npx @modelcontextprotocol/inspector --cli
// --transport http`) or a Tier-1 official SDK client — rather than only by
// Praector's own in-process Go tests or the Praector-owned black-box script. It
// ACTUALLY exercises every required surface as a separate Inspector `--method`
// invocation against the live loopback listener, each preceded by an implicit
// initialize/version-negotiation handshake:
//
//	initialize/version negotiation (implicit on every request),
//	tools/list, resources/list, resources/read,
//	one safe read tool call (praector_project_list), and
//	one safe durable queue-write (praector_task_request) recording a real task
//	through the shared Service/Store path.
//
// It is deliberately OFF the default `go test ./...` path so it never requires a
// network fetch or raises the go toolchain floor: set PRAECTOR_MCP_INSPECTOR to a
// runnable official-client command to execute it, e.g.
//
//	PRAECTOR_MCP_INSPECTOR="npx -y @modelcontextprotocol/inspector --cli --transport http" \
//	  go test ./internal/praector -run TestMCPOfficialClientInteroperability
//
// Each surface is run as `<command> <url> <surface-args>`; every invocation must
// exit successfully. When PRAECTOR_MCP_INSPECTOR is unset the test SKIPS with an
// explicit reason rather than silently passing or pretending the in-process tests
// are authoritative. The official client is never a runtime module dependency;
// Praector's own in-process Go tests are additional non-authoritative coverage,
// not this oracle.
//
// The seam is token-aware: it starts its listener with PRAECTOR_MCP_TOKEN set, so
// the live control plane the official client connects to is bearer-gated. A
// deterministic stdlib HTTP probe first pins both directions of the gate on that
// live listener (WITHOUT a token every request is refused 401 + a WWW-Authenticate:
// Bearer challenge before any JSON-RPC byte; WITH a valid Bearer header it
// dispatches), and every Inspector invocation then presents the header via
// `--header`, so the independent official (non-Go) client is proven to interoperate
// THROUGH the bearer gate, not merely against a tokenless one. This exercises the
// external-conformance oracle against the token, the gap a tokenless seam left open.
func TestMCPOfficialClientInteroperability(t *testing.T) {
	inspector := strings.TrimSpace(os.Getenv("PRAECTOR_MCP_INSPECTOR"))
	if inspector == "" {
		t.Skip("no official MCP client configured; set PRAECTOR_MCP_INSPECTOR to the Inspector CLI or a Tier-1 SDK command to run the authoritative interoperability oracle (documented-runnable by hand against a live daemon)")
	}

	s, cfg := newFakeStore(t)
	svc := &Service{store: s, cfg: cfg}
	p, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	_, coord, err := s.CreateCollectionWithCoordinator(S(p, "id"), "Interop", "Official client probe", "Plan")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PRAECTOR_MCP", "127.0.0.1:0")
	t.Setenv("PRAECTOR_MCP_TOKEN", conformanceToken)
	srv, err := startMCPServer(svc)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	defer srv.Close()
	url := "http://" + ln.Addr().String() + "/mcp"

	// Deterministic both-directions bearer gate on the live daemon-wired listener,
	// independent of the Inspector's own header handling. A 401 is a pre-dispatch
	// HTTP-status fact, so a stdlib client is authoritative for the refusal; the
	// official-client WITH-header interop is proven by the Inspector run below.
	bearerProbe := func(auth string) (int, http.Header, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(b)
	}
	if code, h, b := bearerProbe(""); code != http.StatusUnauthorized || h.Get("WWW-Authenticate") != "Bearer" || strings.Contains(b, "jsonrpc") {
		t.Fatalf("official-client bearer gate: unauthenticated request must be 401 + Bearer challenge with zero JSON-RPC bytes, got code=%d challenge=%q body=%q", code, h.Get("WWW-Authenticate"), b)
	}
	if code, _, b := bearerProbe("Bearer " + conformanceToken); code != http.StatusOK || !strings.Contains(b, "jsonrpc") {
		t.Fatalf("official-client bearer gate: a valid Bearer token must dispatch (200 + JSON-RPC body), got code=%d body=%q", code, b)
	}

	fields := strings.Fields(inspector)
	// Every official-client surface presents the bearer token via `--header`, so the
	// authoritative independent oracle connects THROUGH the token gate (the Inspector
	// CLI's `--header` flag passes an extra HTTP request header).
	run := func(name string, extra ...string) {
		t.Helper()
		args := append(append(append([]string{}, fields[1:]...), "--header", "Authorization: Bearer "+conformanceToken), url)
		args = append(args, extra...)
		cmd := exec.Command(fields[0], args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("official MCP client failed on %s (%v): %s\n%s", name, err, strings.Join(args, " "), out)
		} else {
			t.Logf("official client %s output:\n%s", name, out)
		}
	}

	// Surface 1+2: tools/list (implicit initialize/version negotiation + tool set).
	run("tools/list", "--method", "tools/list")
	// Surface 3: resources/list.
	run("resources/list", "--method", "resources/list")
	// Surface 4: resources/read against a registered-projects resource.
	run("resources/read", "--method", "resources/read", "--uri", "praector://projects")
	// Surface 5: one safe read tool call.
	run("read-tool", "--method", "tools/call", "--tool-name", "praector_project_list")
	// Surface 6: one safe durable queue-write that records a real task.
	run("queue-write", "--method", "tools/call", "--tool-name", "praector_task_request",
		"--tool-arg", "caller="+S(coord, "id"),
		"--tool-arg", "profile=research",
		"--tool-arg", "title=Official client probe",
		"--tool-arg", "objective=Determine X with evidence",
		"--tool-arg", "reason=authoritative official-client queue-write conformance probe",
	)
}
