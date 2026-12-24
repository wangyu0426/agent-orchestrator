package crashcampaign

// Recover is the restart procedure: take the next lease (fencing every older
// owner), trace each unfinished effect to proof or an explicit hold, finish the
// switch, and clear the drain barrier only when nothing is untraced or held.
// opaque means the provider cannot be asked what it received, so a started send
// is ambiguous and must hold. It is idempotent.
func Recover(img Image, d Defects, opaque bool) error {
	gen, err := img.Take("recovery", nil)
	if err != nil {
		return err
	}
	recs, err := img.Read()
	if err != nil {
		return err
	}
	dels, err := img.Deliveries()
	if err != nil {
		return err
	}
	delivered := map[string]bool{}
	for _, dl := range dels {
		delivered[dl.Effect] = true
	}
	type st struct{ intent, begun, done bool }
	states := map[string]*st{}
	var order []string
	for _, r := range recs {
		switch r.Kind {
		case KIntent:
			if states[r.Effect] == nil {
				states[r.Effect] = &st{intent: true}
				order = append(order, r.Effect)
			}
		case KSendBegin:
			if s := states[r.Effect]; s != nil {
				s.begun = true
			}
		case KReceipt, KHold:
			if s := states[r.Effect]; s != nil {
				s.done = true
			}
		}
	}
	for _, e := range order {
		s := states[e]
		if s.done {
			continue
		}
		switch {
		case !s.begun:
			if err := resend(img, d, gen, e); err != nil {
				return err
			}
		case opaque:
			if err := img.Append(Record{Kind: KHold, Gen: gen, Effect: e, Reason: "ambiguous_external"}, d, nil); err != nil {
				return err
			}
		case delivered[e]:
			if d.SkipReceipt {
				continue // seeded defect: assumes the ack was written
			}
			if err := img.Append(Record{Kind: KReceipt, Gen: gen, Effect: e}, d, nil); err != nil {
				return err
			}
		case d.FabricateReceipt:
			if err := img.Append(Record{Kind: KReceipt, Gen: gen, Effect: e}, d, nil); err != nil {
				return err
			}
		default: // provider confirms it never received it: safe to send once
			if err := resend(img, d, gen, e); err != nil {
				return err
			}
		}
	}
	return finish(img, d, gen)
}

func resend(img Image, d Defects, gen int, e string) error {
	if err := img.Append(Record{Kind: KSendBegin, Gen: gen, Effect: e}, d, nil); err != nil {
		return err
	}
	if err := img.Deliver(e, gen); err != nil {
		return err
	}
	return img.Append(Record{Kind: KReceipt, Gen: gen, Effect: e}, d, nil)
}

func finish(img Image, d Defects, gen int) error {
	recs, err := img.Read()
	if err != nil {
		return err
	}
	if err := img.SetSelector("B"); err != nil {
		return err
	}
	set, cleared := false, false
	for _, r := range recs {
		switch r.Kind {
		case KBarrierSet:
			set = true
		case KBarrierClear:
			cleared = true
		}
	}
	if set && !cleared && allTraced(recs) && !hasHold(recs) {
		if err := img.Append(Record{Kind: KBarrierClear, Gen: gen}, d, nil); err != nil {
			return err
		}
	}
	return img.Append(Record{Kind: KRelease, Gen: gen, Owner: "recovery"}, d, nil)
}
