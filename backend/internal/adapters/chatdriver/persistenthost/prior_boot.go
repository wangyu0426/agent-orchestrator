package persistenthost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
)

// Chat hosts started before AO saved process identities can only be dated, by
// the descriptor's startedAt or the launch lock's modification time. Such a
// record is taken to be from a prior boot only when it is older than the current
// boot by more than priorBootMargin.
//
// The margin covers the second-level precision of the boot time, the delay
// between a host starting and writing its records, and, the largest, wall-clock
// corrections: a machine can stamp a record hours off, for instance with its
// hardware clock in local time until NTP syncs, and no UTC offset exceeds 14
// hours. A generous value costs nothing, since every record without an identity
// was written by an AO build that has long been replaced.
const priorBootMargin = 24 * time.Hour

var readBootTime = processidentity.BootTime

func predatesBoot(recordedAt time.Time) bool {
	if recordedAt.Unix() <= 0 {
		return false
	}
	boot, err := readBootTime()
	if err != nil || boot.IsZero() {
		return false
	}
	return recordedAt.Before(boot.Add(-priorBootMargin))
}

// descriptorEvidence is inspectProcessIdentity, extended to date a descriptor
// that has no identity at all. A host that still answers is never written off,
// whatever the clocks say.
func descriptorEvidence(ctx context.Context, d Descriptor) processidentity.Evidence {
	if d.HostIdentity == (processidentity.Identity{}) && predatesBoot(d.StartedAt) && !recordedHostMayBeAlive(ctx, d) {
		return processidentity.PreviousBoot
	}
	return inspectProcessIdentity(d.PID, d.HostIdentity)
}

// recordedHostMayBeAlive sends a request that changes nothing on any host: a
// live one authenticates the token and then rejects the unknown action.
func recordedHostMayBeAlive(ctx context.Context, d Descriptor) bool {
	handshakeCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	conn, err := dialHost(handshakeCtx, d.Address)
	if errors.Is(err, errUnexpectedAddress) {
		return true // Not ours to contact, so nothing is proven.
	}
	if err != nil {
		// Nothing listens there. Windows can take longer than the timeout to
		// refuse a loopback connection, so only the caller giving up is unknown.
		return ctx.Err() != nil
	}
	defer func() { _ = conn.Close() }()
	finishHandshake := bindConnToContext(handshakeCtx, conn)
	var response helloResponse
	err = json.NewEncoder(conn).Encode(hello{Version: ProtocolVersion, Token: d.Token, Action: "probe"})
	if err == nil {
		err = json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&response)
	}
	if finishHandshake(err) != nil {
		// A silent listener could be a hung host; a closed or garbled stream
		// is some other program that now has the port.
		return handshakeCtx.Err() != nil
	}
	return response.OK || response.Error == unknownActionError || response.Error == ErrIncompatible.Error()
}

// evidence is inspectProcessIdentity, extended to date a lock that has no
// identity at all. The pid is not consulted then: any process holding it now
// started in this boot and cannot be the recorded host.
func (o hostLockOwner) evidence() processidentity.Evidence {
	if o.HostIdentity == (processidentity.Identity{}) && predatesBoot(o.recordedAt) {
		return processidentity.PreviousBoot
	}
	return inspectProcessIdentity(o.PID, o.HostIdentity)
}

// readLockFile accepts the current JSON record and the bare pid that older
// builds wrote.
func readLockFile(path string) (hostLockOwner, error) {
	info, err := os.Stat(path)
	if err != nil {
		return hostLockOwner{}, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // AO-owned path derived from validated session id.
	if err != nil {
		return hostLockOwner{}, err
	}
	var owner hostLockOwner
	if pid, atoiErr := strconv.Atoi(strings.TrimSpace(string(data))); atoiErr == nil {
		owner.PID = pid
	} else if err := json.Unmarshal(data, &owner); err != nil {
		owner.PID = 0
	}
	if owner.PID <= 0 {
		return hostLockOwner{}, fmt.Errorf("%w: legacy or malformed launch lock", ErrOwnershipInconclusive)
	}
	owner.recordedAt = info.ModTime()
	return owner, nil
}
