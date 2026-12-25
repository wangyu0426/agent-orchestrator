package crashcampaign

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Record kinds in the ledger.
const (
	KLease        = "lease"
	KRelease      = "release"
	KIntent       = "intent"
	KSendBegin    = "send_begin"
	KReceipt      = "receipt"
	KHold         = "hold"
	KBarrierSet   = "barrier_set"
	KBarrierClear = "barrier_clear"
	KSwitch       = "switch"
)

// Record is one durable ledger line.
type Record struct {
	Kind   string `json:"kind"`
	Gen    int    `json:"gen"`
	Owner  string `json:"owner,omitempty"`
	Effect string `json:"effect,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ErrFenced is a write by an owner that no longer holds the newest lease.
var ErrFenced = errors.New("crashcampaign: write fenced by a newer owner")

// ErrSyncFailed is an injected disk sync failure.
var ErrSyncFailed = errors.New("crashcampaign: journal sync failed")

// Defects are deliberately seeded bugs the checker must detect. Production
// recovery code has none of them.
type Defects struct {
	// NoFence lets a stale owner write.
	NoFence bool `json:"noFence,omitempty"`
	// SkipReceipt makes recovery assume a started send was acknowledged.
	SkipReceipt bool `json:"skipReceipt,omitempty"`
	// FabricateReceipt makes recovery write a receipt with no delivery.
	FabricateReceipt bool `json:"fabricateReceipt,omitempty"`
}

// Image is one disposable state directory.
type Image struct {
	Dir string
}

func (i Image) ledger() string   { return filepath.Join(i.Dir, "ledger.jsonl") }
func (i Image) lock() string     { return filepath.Join(i.Dir, "ledger.lock") }
func (i Image) external() string { return filepath.Join(i.Dir, "external.jsonl") }
func (i Image) selector() string { return filepath.Join(i.Dir, "selector") }

// Read returns every ledger record. A torn or unparseable line is an error.
func (i Image) Read() ([]Record, error) { return readLines[Record](i.ledger()) }

// Deliveries returns the external provider's ground truth.
func (i Image) Deliveries() ([]Delivery, error) { return readLines[Delivery](i.external()) }

// Delivery is one thing the fake external provider actually received.
type Delivery struct {
	Effect string `json:"effect"`
	Gen    int    `json:"gen"`
}

func readLines[T any](path string) ([]T, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []T
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for n := 1; sc.Scan(); n++ {
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", filepath.Base(path), n, err)
		}
		out = append(out, v)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		return nil, fmt.Errorf("%s: torn tail", filepath.Base(path))
	}
	return out, nil
}

func appendLine(path string, v any, sync func(phase string) error) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return err
	}
	if sync != nil {
		if err := sync("before"); err != nil {
			return err
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if sync != nil {
		return sync("after")
	}
	return nil
}

// currentGen returns the newest lease generation. The caller holds the lock.
func (i Image) currentGen() (int, error) {
	recs, err := i.Read()
	if err != nil {
		return 0, err
	}
	g := 0
	for _, r := range recs {
		if r.Kind == KLease && r.Gen > g {
			g = r.Gen
		}
	}
	return g, nil
}

// Append writes one record after the fence check, under the ledger lock.
func (i Image) Append(r Record, d Defects, sync func(phase string) error) error {
	unlock, err := lockFile(i.lock())
	if err != nil {
		return err
	}
	defer unlock()
	if r.Kind != KLease && !d.NoFence {
		g, err := i.currentGen()
		if err != nil {
			return err
		}
		// Only the active lease holder writes: an older generation is stale,
		// a newer or pre-lease one was never granted.
		if g == 0 || r.Gen != g {
			return ErrFenced
		}
	}
	return appendLine(i.ledger(), r, sync)
}

// Take acquires the lease at the next generation, fencing every older owner.
func (i Image) Take(owner string, sync func(phase string) error) (int, error) {
	unlock, err := lockFile(i.lock())
	if err != nil {
		return 0, err
	}
	defer unlock()
	g, err := i.currentGen()
	if err != nil {
		return 0, err
	}
	g++
	return g, appendLine(i.ledger(), Record{Kind: KLease, Gen: g, Owner: owner}, sync)
}

// Deliver is the fake provider receiving an effect.
func (i Image) Deliver(effect string, gen int) error {
	return appendLine(i.external(), Delivery{Effect: effect, Gen: gen}, nil)
}

// SetSelector atomically points the release selector at a release.
func (i Image) SetSelector(release string) error {
	tmp := i.selector() + ".tmp"
	if err := os.WriteFile(tmp, []byte(release), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, i.selector())
}

// Selector returns the current release, or "" when none was set.
func (i Image) Selector() (string, error) {
	b, err := os.ReadFile(i.selector())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}
