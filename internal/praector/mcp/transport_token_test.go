package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// secretToken is the configured bearer token for the token-gated test servers.
const secretToken = "sekret-token-value"

// tokenServer returns an MCP core with the static bearer-token gate configured to
// token and a streaming SSE handler wired, so the GET path is exercisable. An empty
// token leaves the gate inert (byte-identical to the pre-token transport). The
// returned stream records whether the transport ever invoked it, so a refusal can be
// proven to write zero stream bytes.
func tokenServer(token string) (*Server, *stubStream) {
	stream := &stubStream{}
	stub := stubProvider{}
	return &Server{ServerName: "test", ServerVersion: "0.0.0", Tools: stub, Resources: stub, Streams: stream, Token: token}, stream
}

// rpcPost sends one POST carrying method (a JSON-RPC method name) with an optional
// Authorization header, protocol-version header, Host override, and URL query. It
// returns the status, response headers, and body without asserting on them.
func rpcPost(t *testing.T, ts *httptest.Server, method, auth, version, host, query string) (int, http.Header, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method})
	target := ts.URL + EndpointPath
	if query != "" {
		target += "?" + query
	}
	req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	if version != "" {
		req.Header.Set(ProtocolVersionHeader, version)
	}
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

// sseGet opens one SSE GET (advertising text/event-stream) with an optional
// Authorization header, protocol-version header, Host override, and URL query.
func sseGet(t *testing.T, ts *httptest.Server, auth, version, host, query string) (int, http.Header, string) {
	t.Helper()
	target := ts.URL + EndpointPath
	if query != "" {
		target += "?" + query
	}
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	if host != "" {
		req.Host = host
	}
	if version != "" {
		req.Header.Set(ProtocolVersionHeader, version)
	}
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

// TestTokenGate401BeforeToolSurface proves that on a token-gated LOOPBACK server the
// bearer gate runs at the single pre-dispatch site: an unauthenticated tools/list,
// tools/call, resources/list, and SSE GET are ALL rejected with HTTP 401 plus a
// WWW-Authenticate: Bearer challenge, and NOTHING is written to a tool/list body nor
// to the SSE stream (the stream handler is never invoked). A valid header dispatches.
func TestTokenGate401BeforeToolSurface(t *testing.T) {
	srv, stream := tokenServer(secretToken)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	challenged := func(status int, h http.Header, body string) {
		t.Helper()
		if status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", status)
		}
		if got := h.Get("WWW-Authenticate"); got != "Bearer" {
			t.Fatalf("401 must set WWW-Authenticate: Bearer, got %q", got)
		}
		// A refusal is the plain-text http.Error body; no JSON-RPC envelope (the
		// only shape a dispatched tool/resource response takes) may be written.
		if strings.Contains(body, "jsonrpc") {
			t.Fatalf("401 must write no JSON-RPC response, body=%q", body)
		}
	}

	stream.invoked.Store(false)
	// tools/list with no Authorization header.
	if s, h, b := rpcPost(t, ts, "tools/list", "", ProtocolVersion, "", ""); true {
		challenged(s, h, b)
	}
	// tools/list with a malformed Authorization (non-Bearer scheme).
	if s, h, b := rpcPost(t, ts, "tools/list", "Basic "+secretToken, ProtocolVersion, "", ""); true {
		challenged(s, h, b)
	}
	// tools/list with a wrong token value.
	if s, h, b := rpcPost(t, ts, "tools/list", "Bearer wrong-value", ProtocolVersion, "", ""); true {
		challenged(s, h, b)
	}
	// resources/list with no header.
	if s, h, b := rpcPost(t, ts, "resources/list", "", ProtocolVersion, "", ""); true {
		challenged(s, h, b)
	}
	// The SSE GET with a correct version but no token: 401 before serveSSE runs.
	if s, h, b := sseGet(t, ts, "", ProtocolVersion, "", ""); true {
		challenged(s, h, b)
	}
	if stream.invoked.Load() {
		t.Fatal("a 401 token refusal must never invoke the SSE stream handler")
	}

	// A valid Bearer header dispatches tools/list (the gate is not a blanket block).
	if s, _, b := rpcPost(t, ts, "tools/list", "Bearer "+secretToken, ProtocolVersion, "", ""); s != http.StatusOK || !strings.Contains(b, "tools") {
		t.Fatalf("valid token must dispatch tools/list, status=%d body=%q", s, b)
	}
	// The scheme match is case-insensitive (RFC 6750 §2.1).
	if s, _, _ := rpcPost(t, ts, "tools/list", "bearer "+secretToken, ProtocolVersion, "", ""); s != http.StatusOK {
		t.Fatalf("lowercase bearer scheme must dispatch, status=%d", s)
	}
}

// TestTokenGateRejectsQueryToken proves a token supplied ONLY via a query parameter
// (never the Authorization header) is refused with 401 on both the POST and the GET,
// and that the same query alongside a valid header still dispatches.
func TestTokenGateRejectsQueryToken(t *testing.T) {
	srv, stream := tokenServer(secretToken)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	stream.invoked.Store(false)
	if s, h, _ := rpcPost(t, ts, "tools/list", "", ProtocolVersion, "", "token="+secretToken); s != http.StatusUnauthorized || h.Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("query-only token must be 401 on POST, status=%d", s)
	}
	if s, h, b := sseGet(t, ts, "", ProtocolVersion, "", "token="+secretToken); s != http.StatusUnauthorized || h.Get("WWW-Authenticate") != "Bearer" || strings.Contains(b, "data:") {
		t.Fatalf("query-only token must be 401 on GET, status=%d", s)
	}
	if stream.invoked.Load() {
		t.Fatal("query-only token must never invoke the SSE stream")
	}
	// A header-present request with an ignored query value dispatches.
	if s, _, _ := rpcPost(t, ts, "tools/list", "Bearer "+secretToken, ProtocolVersion, "", "token=whatever"); s != http.StatusOK {
		t.Fatalf("header token must dispatch regardless of query, status=%d", s)
	}
}

// TestTokenGateOrdering pins the deterministic gate order origin 403 -> token 401 ->
// version 400 -> dispatch on the POST path: a request tripping all three yields 403
// (origin first); a valid-origin + no-token + bad-version yields 401 (token before
// version); valid-origin + good-token + bad-version yields 400 (version last); and a
// foreign Host still 403s even with a perfect token (origin never reordered away).
func TestTokenGateOrdering(t *testing.T) {
	srv, _ := tokenServer(secretToken)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// A foreign Host is refused before the token check, even with a valid token.
	if s, _, _ := rpcPost(t, ts, "tools/list", "Bearer "+secretToken, ProtocolVersion, "evil.example:8765", ""); s != http.StatusForbidden {
		t.Fatalf("foreign Host must 403 before the token gate, status=%d", s)
	}
	// Discriminating cell for origin-before-token: a foreign Host that ALSO trips the
	// token gate (no Authorization) and the version gate (bad header) must yield 403,
	// NOT the 401 a bearer-above-authority reorder would emit. This is the single edge
	// that anti-reorder locks the fixed order (origin 403 -> token 401 -> version 400);
	// the valid-token case above passes under both orders, so only this one pins it.
	if s, _, _ := rpcPost(t, ts, "tools/list", "", "2024-11-05", "evil.example:8765", ""); s != http.StatusForbidden {
		t.Fatalf("foreign-origin+no-token+bad-version must 403 (origin first, not 401), status=%d", s)
	}
	// Valid-origin (loopback) + no token + bad version -> 401 (token precedes version).
	if s, _, _ := rpcPost(t, ts, "tools/list", "", "2024-11-05", "", ""); s != http.StatusUnauthorized {
		t.Fatalf("valid-origin+no-token+bad-version must be 401, status=%d", s)
	}
	// Valid-origin + good token + bad version -> 400 (the version gate).
	if s, _, _ := rpcPost(t, ts, "tools/list", "Bearer "+secretToken, "2024-11-05", "", ""); s != http.StatusBadRequest {
		t.Fatalf("valid-origin+good-token+bad-version must be 400, status=%d", s)
	}
	// All three valid -> dispatch (200).
	if s, _, _ := rpcPost(t, ts, "tools/list", "Bearer "+secretToken, ProtocolVersion, "", ""); s != http.StatusOK {
		t.Fatalf("all gates satisfied must dispatch, status=%d", s)
	}
}

// TestTokenGateGETEqualsPOST proves the single pre-dispatch gate makes the SSE GET
// and the POST path agree on every shared refusal: a foreign Host is 403, a missing
// token is 401, and a good token + bad version is 400 — on BOTH methods, so the
// token enforcement cannot diverge between GET and POST. The final row is the
// discriminating origin-before-token cell for both methods at once: a foreign Host
// that also trips the token gate (no Authorization) and the version gate (bad header)
// is 403 on both, not the 401 a bearer-above-authority reorder would emit.
func TestTokenGateGETEqualsPOST(t *testing.T) {
	srv, _ := tokenServer(secretToken)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	cases := []struct {
		name     string
		host     string
		auth     string
		version  string
		wantPost int
		wantGet  int
	}{
		{"foreign origin", "evil.example:8765", "Bearer " + secretToken, ProtocolVersion, http.StatusForbidden, http.StatusForbidden},
		{"foreign origin + no token + bad version", "evil.example:8765", "", "2024-11-05", http.StatusForbidden, http.StatusForbidden},
		{"no token", "", "", ProtocolVersion, http.StatusUnauthorized, http.StatusUnauthorized},
		{"bad version", "", "Bearer " + secretToken, "2024-11-05", http.StatusBadRequest, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ps, _, _ := rpcPost(t, ts, "tools/list", tc.auth, tc.version, tc.host, "")
			// For the GET the version header is required to pass the version gate;
			// a wrong version (non-empty) is the 400 the POST also gives.
			gs, _, _ := sseGet(t, ts, tc.auth, tc.version, tc.host, "")
			if ps != tc.wantPost {
				t.Errorf("POST status = %d, want %d", ps, tc.wantPost)
			}
			if gs != tc.wantGet {
				t.Errorf("GET status = %d, want %d", gs, tc.wantGet)
			}
			if ps != gs {
				t.Errorf("GET and POST must gate identically: post=%d get=%d", ps, gs)
			}
		})
	}
}

// TestTokenAbsentIsByteIdentical proves that with NO token configured the transport
// is inert to the gate: a tokenless server dispatches a loopback tools/list with no
// Authorization header (matching the pre-token behavior) and never emits a 401.
func TestTokenAbsentIsByteIdentical(t *testing.T) {
	srv, _ := tokenServer("")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	if s, _, _ := rpcPost(t, ts, "tools/list", "", ProtocolVersion, "", ""); s != http.StatusOK {
		t.Fatalf("tokenless server must dispatch without a header, status=%d", s)
	}
	if s, _, _ := rpcPost(t, ts, "tools/list", "Bearer anything", ProtocolVersion, "", ""); s != http.StatusOK {
		t.Fatalf("tokenless server must ignore an Authorization header, status=%d", s)
	}
}

// TestHealthUngatedAndInfoFree pins the /health disposition: it is a separate mux
// path OUTSIDE the serveStreamable gate, so even on a token-gated server it answers
// WITHOUT an Authorization header and is strictly info-free (only the literal "ok",
// no tool/endpoint/version disclosure), so no info-bearing route bypasses the gate.
func TestHealthUngatedAndInfoFree(t *testing.T) {
	srv, _ := tokenServer(secretToken)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/health must answer 200 ungated, got %d", resp.StatusCode)
	}
	body := strings.TrimSpace(string(b))
	if body != "ok" {
		t.Fatalf("/health must be strictly info-free (only \"ok\"), got %q", body)
	}
	// And it must NOT require a token (no 401).
	if resp.StatusCode == http.StatusUnauthorized {
		t.Fatal("/health must not be token-gated")
	}
}

// TestBearerTokenExtraction pins the header parser directly: Bearer scheme match is
// case-insensitive, the remainder (trimmed) is the token, and absent / non-Bearer /
// bare-scheme / wrong-scheme headers yield the empty string.
func TestBearerTokenExtraction(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"Bearer abc", "abc"},
		{"bearer abc", "abc"},
		{"BEARER abc", "abc"},
		{"Bearer  spaced  ", "spaced"},
		{"", ""},
		{"Basic abc", ""},
		{"Bearer", ""},
		{"Token abc", ""},
		{"Bearer ", ""},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodPost, EndpointPath, nil)
		if tc.header != "" {
			r.Header.Set("Authorization", tc.header)
		}
		if got := bearerToken(r); got != tc.want {
			t.Errorf("bearerToken(Authorization=%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}
