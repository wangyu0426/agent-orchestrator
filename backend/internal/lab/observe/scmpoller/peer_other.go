//go:build !linux

package scmpoller

import (
	"fmt"
	"net"
)

// peerUID is unsupported off Linux, so every peer is rejected and the
// embedded path stays in use. The isolation experiment is Linux-only.
func peerUID(net.Conn) (uint32, error) {
	return 0, fmt.Errorf("%w: peer credentials unsupported on this platform", ErrInvalidPeer)
}
