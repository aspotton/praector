package mcp

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// EndpointPath is the single streamable-HTTP endpoint the MCP server serves.
// Clients POST JSON-RPC messages here; the server replies with a JSON-RPC
// response body (or 202 Accepted for notifications).
const EndpointPath = "/mcp"

// Handler returns the MCP streamable-HTTP handler. It implements the "Streamable
// HTTP" transport: each POST carries one JSON-RPC message answered with one
// JSON-RPC response (or 202 Accepted for notifications), and a GET that advertises
// text/event-stream opens a server-initiated SSE observation stream (when a
// StreamHandler is wired).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(EndpointPath, s.serveStreamable)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

func (s *Server) serveStreamable(w http.ResponseWriter, r *http.Request) {
	// DNS-rebinding / local-listener hardening runs BEFORE any method-specific
	// dispatch or stream open, so the GET and POST paths cannot diverge (DEC).
	// Before reading, decoding, dispatching, or writing a single byte, the
	// request's Host/local-authority and Origin must resolve to the loopback
	// authority this server binds. A foreign or opaque (literal-null) Origin/Host
	// is rejected with 403 before a stream opens or any handler runs. This is
	// defense in depth on top of the authoritative socket bind gate
	// (NewLoopbackServer/IsLoopbackAddr); it does not replace them.
	//
	// A FOREIGN server (allow_external opt-in + a genuinely non-loopback bind, as
	// derived once at construction) runs the reduced check below INSTEAD of
	// requestAuthorized. A loopback server — including allow_external=true bound to
	// a loopback address, whose foreign flag stays false — runs requestAuthorized
	// UNCHANGED, byte-identical to the default DNS-rebinding defense.
	if s.foreign {
		if !foreignRequestAuthorized(r) {
			http.Error(w, "forbidden: request origin not allowed", http.StatusForbidden)
			return
		}
	} else if !requestAuthorized(r) {
		http.Error(w, "forbidden: request authority is not loopback", http.StatusForbidden)
		return
	}
	// The static bearer-token gate runs HERE, above the method switch and above
	// the per-method MCP-Protocol-Version 400 gate, so exactly ONE check covers the
	// GET (SSE), the POST (tools/call, tools/list, resources) and every loopback /
	// foreign variant identically. The deterministic order is therefore
	// origin 403 -> token 401 -> version 400 -> dispatch, never reordered. It is
	// enforced whenever a token is configured, INDEPENDENT of the foreign flag: a
	// token set on a loopback bind still 401s an unauthenticated request. When no
	// token is configured the check is inert and the path is byte-identical to the
	// pre-token behavior. A refused request sets the RFC 6750 §3
	// `WWW-Authenticate: Bearer` challenge and writes nothing to a handler/stream.
	if !s.tokenAuthorized(r) {
		w.Header().Set("WWW-Authenticate", bearerChallenge)
		http.Error(w, "unauthorized: missing or invalid bearer token", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.serveSSE(w, r)
	case http.MethodPost:
		s.servePOST(w, r)
	default:
		w.Header().Set("Allow", http.MethodPost+", OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// serveSSE handles a GET on the endpoint. A client that does not advertise
// text/event-stream receives the historical 405 (so the POST-only surface is
// unchanged for non-streaming clients); one that does gets the stream only when
// it names the implemented revision in MCP-Protocol-Version; when it sends no
// header at all the endpoint answers 405 ("no SSE stream") instead of 400, and
// is otherwise handed to the injected StreamHandler. When no StreamHandler is
// wired the endpoint keeps returning 405 for every GET.
func (s *Server) serveSSE(w http.ResponseWriter, r *http.Request) {
	if !acceptsEventStream(r) {
		w.Header().Set("Allow", http.MethodPost+", OPTIONS")
		http.Error(w, "streamable GET not supported; POST JSON-RPC to "+EndpointPath, http.StatusMethodNotAllowed)
		return
	}
	// Unlike POST (where initialize may omit the header because a body names the
	// version), a GET carries no JSON-RPC body. The official Streamable-HTTP
	// clients open this OPTIONAL stream at connect time, before initialize has
	// negotiated a version, so they send no header yet — and per the 2025-06-18
	// contract a GET is answered either with a stream or with 405. A missing
	// header is therefore refused with 405 (benign "no SSE stream": clients keep
	// working over POST), while a present-but-unsupported revision stays a 400,
	// matching POST's header gate. Nothing is written on either refusal.
	if v := r.Header.Get(ProtocolVersionHeader); v != ProtocolVersion {
		if v == "" {
			w.Header().Set("Allow", http.MethodPost+", OPTIONS")
			http.Error(w, "no SSE stream without a negotiated "+ProtocolVersionHeader+"; POST JSON-RPC to "+EndpointPath, http.StatusMethodNotAllowed)
			return
		}
		http.Error(w, fmt.Sprintf("invalid %s header (want %s)", ProtocolVersionHeader, ProtocolVersion), http.StatusBadRequest)
		return
	}
	if s.Streams == nil {
		w.Header().Set("Allow", http.MethodPost+", OPTIONS")
		http.Error(w, "streamable GET not supported; POST JSON-RPC to "+EndpointPath, http.StatusMethodNotAllowed)
		return
	}
	s.Streams.ServeSSE(w, r)
}

// acceptsEventStream reports whether the request's Accept header includes the SSE
// media type (text/event-stream), honoring the */* and text/* wildcards.
func acceptsEventStream(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept"), ",") {
		tok := strings.TrimSpace(part)
		if i := strings.IndexByte(tok, ';'); i >= 0 {
			tok = strings.TrimSpace(tok[:i])
		}
		if tok == "text/event-stream" || tok == "*/*" || tok == "text/*" {
			return true
		}
	}
	return false
}

// servePOST handles the request/response half of the transport: one JSON-RPC
// message answered by one JSON-RPC response (or 202 Accepted for a notification).
func (s *Server) servePOST(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeJSON(w, errorResponse(nil, codeParseError, "failed to read request body", nil))
		return
	}
	req, derr := decodeRequest(body)
	if derr != nil {
		writeJSON(w, errorResponse(nil, codeParseError, derr.Error(), nil))
		return
	}
	// Per the 2025-06-18 Streamable-HTTP contract, every request after
	// initialize must carry MCP-Protocol-Version naming a revision this server
	// implements. Praector does not implement any pre-2025-06-18 revision, so a
	// missing or unsupported header is a plain 400 (it does not silently assume
	// 2025-03-26). initialize itself may omit the header.
	if req.Method != methodInitialize {
		if v := r.Header.Get(ProtocolVersionHeader); v != ProtocolVersion {
			http.Error(w, fmt.Sprintf("invalid or missing %s header (want %s)", ProtocolVersionHeader, ProtocolVersion), http.StatusBadRequest)
			return
		}
	}
	resp := s.handle(req)
	if resp == nil {
		// Notification: acknowledged with no body.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, *resp)
}

// requestAuthorized reports whether an inbound Streamable-HTTP request targets
// the loopback authority this server binds, guarding against DNS rebinding and
// other cross-origin attacks against a local, unauthenticated listener. The
// Host/local-authority must be loopback, and when a browser Origin header is
// present it must be an http/https origin whose host is loopback and whose port
// matches the request authority (fail closed). A request with no Origin (a
// non-browser client) is accepted on the Host check alone. A literal "null" or
// otherwise-opaque/unparsable Origin names no loopback authority to validate and
// is therefore refused, exactly like a foreign Origin.
func requestAuthorized(r *http.Request) bool {
	if !loopbackAuthority(r.Host) {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	// An opaque "null" origin (file:// pages, sandboxed/unique-origin contexts,
	// or a client that sends the literal string "null") carries no host to bind
	// against the loopback authority; per the 2025-06-18 Transports security
	// guidance it is rejected before dispatch rather than treated as absent.
	if origin == "null" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if !loopbackAuthority(u.Host) {
		return false
	}
	return authorityPort(u.Host) == authorityPort(r.Host)
}

// foreignRequestAuthorized is the REDUCED authority check used only by a foreign
// server (the allow_external opt-in bound to a non-loopback address). It is a
// DNS-rebinding / CSRF-shaped defense-in-depth control, NOT authentication or
// access control: it never verifies the caller's identity and must never be
// described as authorization. A foreign Host with NO Origin (a non-browser
// client) is dispatched. A literal "null" (opaque/unique) Origin is refused. A
// non-empty Origin must be http/https and its port must match the request Host's
// port, which stops a page served from another origin/port from reaching this
// unauthenticated listener. Unlike requestAuthorized it does NOT require the
// Host or Origin host to be loopback, since the whole point of the opt-in is to
// serve a non-loopback bind.
func foreignRequestAuthorized(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	if origin == "null" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return authorityPort(u.Host) == authorityPort(r.Host)
}

// bearerChallenge is the RFC 6750 §3 challenge value set on every 401 the token
// gate emits, so an HTTP client learns it must present a bearer credential.
const bearerChallenge = "Bearer"

// tokenAuthorized reports whether the request presents the configured static
// bearer token. When no token is configured (s.Token empty) the gate is inert and
// every request passes, leaving a tokenless server byte-identical to the pre-token
// transport. When a token is configured the presented value is read ONLY from the
// Authorization header (never a query parameter or the body) as the Bearer scheme
// and compared to the configured token with a constant-time full-slice compare. The
// compare deliberately has NO length pre-branch: subtle.ConstantTimeCompare is
// called on the two complete slices and returns 1 only when both length and every
// byte match, so neither an early exit nor a timing side-channel leaks the shared
// secret (a mismatched-length token simply compares to 0). It is transport
// authentication only — presenting the secret proves nothing about which tool may
// be called; the privileged/review/acceptance gates are unchanged.
func (s *Server) tokenAuthorized(r *http.Request) bool {
	if s.Token == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(bearerToken(r)), []byte(s.Token)) == 1
}

// bearerToken extracts the bearer credential from the Authorization header,
// matching the scheme case-insensitively per RFC 6750 §2.1 and treating the
// remainder as the token. It returns the empty string when the header is absent,
// names a scheme other than Bearer, or is malformed — any of which fails the
// constant-time compare against a configured (non-empty) token. It never reads a
// query parameter or request body, so a `?token=` value is never honored.
func bearerToken(r *http.Request) string {
	const prefix = "bearer "
	v := r.Header.Get("Authorization")
	if len(v) >= len(prefix) && strings.EqualFold(v[:len(prefix)], prefix) {
		return strings.TrimSpace(v[len(prefix):])
	}
	return ""
}

// loopbackAuthority reports whether a "host[:port]" authority names a loopback
// interface: the hostname "localhost" or a 127.0.0.0/8 or [::1] address. A bare
// or non-loopback host is refused.
func loopbackAuthority(authority string) bool {
	host, _, err := net.SplitHostPort(authority)
	if err != nil {
		host = authority
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// authorityPort returns the port component of a "host[:port]" authority, or the
// empty string when no explicit port is present.
func authorityPort(authority string) string {
	if _, port, err := net.SplitHostPort(authority); err == nil {
		return port
	}
	return ""
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// IsLoopbackAddr reports whether an ip:port listen address resolves to a
// loopback interface only. An explicit loopback IP (127.0.0.0/8 or ::1) or the
// hostname "localhost" is accepted; any other host is rejected. A bare ":port"
// (empty host) is NOT loopback: Go binds an empty-host address to the wildcard
// 0.0.0.0/[::] (every interface), which would silently expose the unauthenticated
// listener beyond loopback, so an empty host is refused.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" {
		// Empty host means "all interfaces" to Go's net package, not loopback.
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// A non-IP hostname that is not "localhost" could resolve anywhere.
		return false
	}
	return ip.IsLoopback()
}

// NewLoopbackServer builds an *http.Server bound to addr. By default addr must be
// loopback-only, preserving the local, unauthenticated boundary (decision
// DEC-aacb7bfc23: auth/identity deferred). The single exception is the explicit,
// default-OFF opt-in: when srv.AllowNonLoopback is set the non-loopback bind is
// permitted, and the derived per-server foreign flag (srv.AllowNonLoopback &&
// !IsLoopbackAddr(addr)) is recorded BEFORE Handler() is captured so serveStreamable
// selects the reduced DNS-rebinding/CSRF-shaped Origin check for foreign hosts.
// A flag-on + loopback addr leaves foreign false and stays byte-identical to the
// strict path. The relaxation never derives authentication or access control.
//
// A genuinely non-loopback bind additionally requires a shared bearer token: when
// the addr is non-loopback AND srv.Token is empty, construction FAILS with an
// actionable error naming the PRAECTOR_MCP_TOKEN variable (never its value), reusing
// the refusing-%q precedent. This is the fail-closed floor behind the token model — a
// non-loopback control plane may never be served open. It is checked BEFORE the
// handler is captured, so nothing serves a byte. A non-loopback bind that DOES set a
// token proceeds under the reduced foreign Origin check, with every request still
// gated by the bearer check in serveStreamable. A loopback bind (token or not) is
// untouched.
func NewLoopbackServer(addr string, srv *Server) (*http.Server, error) {
	loopback := IsLoopbackAddr(addr)
	if !loopback && !srv.AllowNonLoopback {
		return nil, fmt.Errorf("MCP listener must bind loopback only; refusing %q (set [mcp] allow_external = true or PRAECTOR_MCP_ALLOW_EXTERNAL=1 to opt into a non-loopback bind)", addr)
	}
	if !loopback && srv.Token == "" {
		return nil, fmt.Errorf("MCP listener refusing to bind non-loopback address %q without authentication: set a shared bearer token via [mcp] token or PRAECTOR_MCP_TOKEN before exposing the control plane beyond loopback (the token value is never logged)", addr)
	}
	// Set the derived flag on the Server BEFORE srv.Handler() captures the
	// receiver, because serveStreamable is a *Server method and reads foreign via
	// the captured pointer at request time.
	srv.foreign = srv.AllowNonLoopback && !loopback
	return &http.Server{Addr: addr, Handler: srv.Handler()}, nil
}
