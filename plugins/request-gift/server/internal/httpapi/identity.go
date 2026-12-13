package httpapi

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	gr "bywork.internal/plugins/request-gift/giftrequest"
)

// Headers injected by the Bywork gateway. The service never takes identity
// from the request body, and the agent never sets these: the gateway does,
// after authenticating the RM's session.
const (
	HeaderGatewayToken = "X-Bywork-Gateway-Token"
	HeaderActorID      = "X-Bywork-Actor-Id"
	HeaderActorKind    = "X-Bywork-Actor-Kind"
	HeaderActorPerms   = "X-Bywork-Actor-Permissions" // comma separated
	HeaderGesture      = "X-Bywork-Gesture"           // "click", set by the UI shell
	HeaderTraceID      = "X-Bywork-Trace-Id"
)

var errUnauthenticated = errors.New("missing or invalid credentials")

// Auth holds the shared secrets that prove a request came through the gateway
// or from a known system caller. An empty secret rejects every request on
// that route (fail closed).
type Auth struct {
	GatewayToken string // RM routes and the MCP endpoint
	ITSMToken    string // ITSM callback
	VIPOpsToken  string // VIP OPS callback
	JobToken     string // XXL-Job heartbeat
}

func tokenOK(want, got string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if v, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// ActorFromHeaders reads the gateway-injected identity. It is shared by the
// HTTP API and the MCP endpoint.
func ActorFromHeaders(a Auth, h http.Header) (gr.Actor, error) {
	if !tokenOK(a.GatewayToken, h.Get(HeaderGatewayToken)) {
		return gr.Actor{}, errUnauthenticated
	}
	id, kind := strings.TrimSpace(h.Get(HeaderActorID)), strings.TrimSpace(h.Get(HeaderActorKind))
	if id == "" || kind == "" {
		return gr.Actor{}, errUnauthenticated
	}
	var perms []string
	for _, p := range strings.Split(h.Get(HeaderActorPerms), ",") {
		if p = strings.TrimSpace(p); p != "" {
			perms = append(perms, p)
		}
	}
	return gr.Actor{ID: id, Kind: kind, Permissions: perms}, nil
}

// TraceID returns the caller's trace id or a new random one.
func TraceID(h http.Header) string {
	if t := strings.TrimSpace(h.Get(HeaderTraceID)); t != "" && len(t) <= 128 {
		return t
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
