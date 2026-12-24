package session

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// listedArtifactTTL bounds how stale the artifact files on a session list can
// be. Listing walks each session's artifact tree (up to sessionartifacts.MaxVisited
// entries) and, for new files, writes rows, so doing it for every session on
// every board refresh made the list take seconds with artifact-heavy sessions.
// A single-session read (Get) and the artifact observer's poll are not cached.
const listedArtifactTTL = 15 * time.Second

// listedArtifactMax caps remembered sessions; expired entries are swept first.
const listedArtifactMax = 4096

type listedArtifactKey struct{}

// withListedArtifacts marks ctx as a list read, which may reuse a recent
// artifact listing.
func withListedArtifacts(ctx context.Context) context.Context {
	return context.WithValue(ctx, listedArtifactKey{}, true)
}

func useListedArtifacts(ctx context.Context) bool {
	v, _ := ctx.Value(listedArtifactKey{}).(bool)
	return v
}

type listedArtifactEntry struct {
	at    time.Time
	files []domain.SessionArtifactFile
}

type listedArtifactCache struct {
	mu      sync.Mutex
	entries map[domain.SessionID]listedArtifactEntry
}

// get returns a copy of the session's listing if it is fresh, else scans.
// Failed scans are not remembered.
func (c *listedArtifactCache) get(id domain.SessionID, now time.Time, scan func() ([]domain.SessionArtifactFile, error)) ([]domain.SessionArtifactFile, error) {
	c.mu.Lock()
	if e, ok := c.entries[id]; ok && now.Sub(e.at) >= 0 && now.Sub(e.at) < listedArtifactTTL {
		c.mu.Unlock()
		return slices.Clone(e.files), nil
	}
	c.mu.Unlock()
	files, err := scan()
	if err != nil {
		return files, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[domain.SessionID]listedArtifactEntry{}
	}
	if len(c.entries) >= listedArtifactMax {
		for k, e := range c.entries {
			if now.Sub(e.at) >= listedArtifactTTL {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= listedArtifactMax {
			// Full of fresh entries: keep them (a repeated large list keeps
			// its hits) and skip admitting this one.
			return files, nil
		}
	}
	c.entries[id] = listedArtifactEntry{at: now, files: slices.Clone(files)}
	return files, nil
}

func (c *listedArtifactCache) forget(id domain.SessionID) {
	c.mu.Lock()
	delete(c.entries, id)
	c.mu.Unlock()
}
