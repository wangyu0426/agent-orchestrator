package session

import (
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// A full cache keeps its fresh entries instead of resetting, so a list larger
// than the cap still hits for the sessions already remembered.
func TestListedArtifactCacheKeepsEntriesWhenFull(t *testing.T) {
	var c listedArtifactCache
	now := time.Now()
	scans := 0
	scan := func() ([]domain.SessionArtifactFile, error) { scans++; return nil, nil }
	for i := 0; i < listedArtifactMax+10; i++ {
		_, _ = c.get(domain.SessionID(fmt.Sprintf("s-%d", i)), now, scan)
	}
	scans = 0
	for i := 0; i < listedArtifactMax; i++ {
		_, _ = c.get(domain.SessionID(fmt.Sprintf("s-%d", i)), now, scan)
	}
	if scans != 0 {
		t.Fatalf("rescanned %d cached sessions after the cache filled", scans)
	}
}
