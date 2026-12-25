package controllers

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
)

// ownerCapability is one route group's operator capability. Each group keeps
// its own token and error code; only the check is shared.
type ownerCapability struct {
	// digest is the SHA-256 of the configured token. Zero means unconfigured,
	// which refuses every request.
	digest [32]byte
	// code is the API error code for a missing or wrong capability.
	code string
	// scope is a plural noun phrase that starts the refusal message.
	scope string
}

// authorize admits a loopback request that presents the configured capability
// and does not name an agent session. The session header is self-declared, so
// it can only refuse a request: its absence authorizes nothing.
func (o ownerCapability) authorize(w http.ResponseWriter, r *http.Request) bool {
	if requestscope.IsLAN(r.Context()) {
		envelope.WriteError(w, r, apierr.Forbidden("LOOPBACK_ONLY", o.scope+" are loopback-only"))
		return false
	}
	if caller.From(r.Context()) != "" {
		envelope.WriteError(w, r, apierr.Forbidden(o.code, o.scope+" require an owner shell"))
		return false
	}
	if !bearerMatchesDigest(r, o.digest) {
		envelope.WriteError(w, r, apierr.Forbidden(o.code, o.scope+" require the configured owner capability"))
		return false
	}
	return true
}

// bearerMatchesDigest reports whether the request's bearer token hashes to
// digest. A zero digest matches nothing.
func bearerMatchesDigest(r *http.Request, digest [32]byte) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	got := sha256.Sum256([]byte(token))
	return ok && token != "" && digest != ([32]byte{}) &&
		subtle.ConstantTimeCompare(got[:], digest[:]) == 1
}
