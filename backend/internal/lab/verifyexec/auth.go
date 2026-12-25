package verifyexec

import (
	"crypto/ed25519"
	"strconv"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/switchexec"
)

// Action names the consequential operation an authorization covers.
type Action string

// Actions.
const (
	ActionRollback Action = "rollback"
	ActionResume   Action = "resume"
)

// Authorization is the owner's signed, expiring, single-use permission for one
// action on one switch plan. The verifier holds only the public key.
type Authorization struct {
	Action     Action    `json:"action"`
	PlanDigest string    `json:"planDigest"`
	Approver   string    `json:"approver"`
	Nonce      string    `json:"nonce"`
	Expires    time.Time `json:"expires"`
	Signature  []byte    `json:"signature"`
}

func authMessage(a Authorization) []byte {
	return []byte("verify-authorization-v1\x00" + string(a.Action) + "\x00" + a.PlanDigest + "\x00" + a.Approver +
		"\x00" + a.Nonce + "\x00" + strconv.FormatInt(a.Expires.UTC().UnixNano(), 10))
}

// Authorize signs an authorization. It is the owner's tool.
func Authorize(key ed25519.PrivateKey, action Action, approver, nonce string, p switchexec.Plan, expires time.Time) Authorization {
	a := Authorization{Action: action, PlanDigest: p.Digest(), Approver: approver, Nonce: nonce, Expires: expires}
	a.Signature = ed25519.Sign(key, authMessage(a))
	return a
}

func (a Authorization) check(pub ed25519.PublicKey, p switchexec.Plan, action Action, executor string, now time.Time) error {
	if a.Action != action || a.Approver == "" || a.Approver == executor || a.Nonce == "" ||
		len(pub) != ed25519.PublicKeySize || a.PlanDigest != p.Digest() ||
		!ed25519.Verify(pub, authMessage(a), a.Signature) {
		return ErrNotAuthorized
	}
	if !now.Before(a.Expires) {
		return ErrAuthExpired
	}
	return nil
}
