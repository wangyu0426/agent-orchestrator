package crashcampaign

import "fmt"

// Breach codes.
const (
	BDoubleOwner         = "double_owner"
	BDuplicateEffect     = "duplicate_effect"
	BLostReceipt         = "lost_receipt"
	BReceiptWithoutProof = "receipt_without_proof"
	BUntracedEffect      = "untraced_effect"
	BUnacceptedEffect    = "unaccepted_effect"
	BUnsafeResume        = "barrier_cleared_unsafe"
	BSelector            = "selector_invalid"
	BLedgerCorrupt       = "ledger_corrupt"
)

// Breach is one violated invariant.
type Breach struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// Check independently traces the final state of an image. It reads only the
// ledger, the external provider's ground truth and the selector.
func Check(img Image) []Breach {
	var out []Breach
	add := func(c, f string, a ...any) { out = append(out, Breach{c, fmt.Sprintf(f, a...)}) }
	recs, err := img.Read()
	if err != nil {
		return []Breach{{BLedgerCorrupt, err.Error()}}
	}
	dels, err := img.Deliveries()
	if err != nil {
		return []Breach{{BLedgerCorrupt, err.Error()}}
	}
	cur := 0
	intent, receipt, hold := map[string]bool{}, map[string]bool{}, map[string]bool{}
	cleared := false
	for i, r := range recs {
		switch {
		case r.Kind == KLease:
			if r.Gen <= cur {
				add(BDoubleOwner, "record %d: lease generation %d does not exceed %d", i, r.Gen, cur)
			} else {
				cur = r.Gen
			}
		case r.Gen < cur:
			add(BDoubleOwner, "record %d: %s written by generation %d after generation %d took over", i, r.Kind, r.Gen, cur)
		case r.Gen > cur:
			add(BDoubleOwner, "record %d: %s written under generation %d that no lease granted (newest %d)", i, r.Kind, r.Gen, cur)
		}
		switch r.Kind {
		case KIntent:
			intent[r.Effect] = true
		case KReceipt:
			receipt[r.Effect] = true
		case KHold:
			hold[r.Effect] = true
		case KBarrierClear:
			cleared = true
		}
	}
	count := map[string]int{}
	for _, d := range dels {
		count[d.Effect]++
	}
	for e, n := range count {
		if n > 1 {
			add(BDuplicateEffect, "effect %s delivered %d times", e, n)
		}
		if !intent[e] {
			add(BUnacceptedEffect, "effect %s delivered without an accepted intent", e)
		}
	}
	untraced := false
	for e := range intent {
		switch {
		case receipt[e] && count[e] == 0:
			add(BReceiptWithoutProof, "effect %s has a receipt but no delivery", e)
		case receipt[e], hold[e]:
		case count[e] > 0:
			untraced = true
			add(BLostReceipt, "effect %s was delivered but has no receipt or hold", e)
		default:
			untraced = true
			add(BUntracedEffect, "effect %s has neither proof nor hold", e)
		}
	}
	if cleared && (untraced || len(hold) > 0) {
		add(BUnsafeResume, "barrier cleared while an effect is untraced or held")
	}
	if s, err := img.Selector(); err != nil || (s != "" && s != "B") {
		add(BSelector, "selector %q (%v)", s, err)
	}
	return out
}
