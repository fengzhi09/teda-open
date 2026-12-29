package feedback

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"strings"
	"unicode"
)

func tokens(values ...string) bool {
	for _, value := range values {
		if value == "" || len(value) > 160 || strings.ContainsRune("-_.:+@", rune(value[0])) {
			return false
		}
		for _, ch := range value {
			if !unicode.IsLetter(ch) && !unicode.IsDigit(ch) && !strings.ContainsRune("-_.:+@", ch) {
				return false
			}
		}
	}
	return true
}

func layer(value string) bool {
	switch value {
	case "L1", "L2", "L3", "L4":
		return true
	default:
		return false
	}
}

func scored(value string) bool {
	return value == "L2" || value == "L3" || value == "L4"
}

func (h Handling) valid() bool {
	return layer(h.Layer) && (!h.UserDecision || scored(h.Layer)) &&
		tokens(h.ID, h.IssueID, h.TaskID, h.RunID, h.ActorID, h.ActorVersion, h.GoalRevision,
			h.BSPID, h.BSPRevision, h.Industry, h.Profession, h.Category)
}

func (f Fact) validate() error {
	if !tokens(f.EventID, f.EvidenceID) || f.At.IsZero() || f.At.UTC().Year() < 1 || f.At.UTC().Year() > 9999 {
		return ErrInvalid
	}
	count := 0
	for _, found := range []bool{f.Handling != nil, f.Decision != nil, f.Ask != nil, f.Transfer != nil, f.Disposition != nil, f.Delegation != nil} {
		if found {
			count++
		}
	}
	if count != 1 {
		return ErrInvalid
	}
	valid := false
	switch {
	case f.Handling != nil:
		valid = f.Handling.valid()
	case f.Transfer != nil:
		t := f.Transfer
		valid = tokens(t.FromID) && t.Receiver.valid() && !t.Receiver.UserDecision
		if offer := t.LocalOffer; offer != nil {
			valid = valid && tokens(offer.CommandID, offer.TargetRef, offer.PermissionScope, offer.OfferDigest) && offer.RemainingSteps >= 0
		}
	case f.Decision != nil:
		d := f.Decision
		valid = tokens(d.HandlingID, d.PointID) && (d.Type == "" || tokens(d.Type)) && d.Order > 0 &&
			(d.Score == nil || (!math.IsNaN(*d.Score) && *d.Score >= 0 && *d.Score <= 100))
	case f.Ask != nil:
		valid = f.Ask.valid()
	case f.Disposition != nil:
		d := f.Disposition
		valid = tokens(d.HandlingID) && (d.Outcome == "direct" || d.Outcome == "assisted" || d.Outcome == "failed")
	case f.Delegation != nil:
		d := f.Delegation
		valid = ((d.FromLayer == "L4" && d.ToLayer == "L3") || (d.FromLayer == "L3" && d.ToLayer == "L2")) &&
			tokens(d.TaskID, d.RunID, d.FromID, d.ToID, d.BSPID, d.BSPRevision, d.Industry, d.Profession, d.ActorVersion)
	}
	if !valid {
		return ErrInvalid
	}
	return nil
}

func (a Ask) valid() bool {
	if !tokens(a.HandlingID, a.TargetRef, a.CommandID) || (a.SourceProof != "" && !tokens(a.SourceProof)) {
		return false
	}
	switch a.Phase {
	case "entry", "sent", "answered", "declined", "denied", "timeout":
		return a.Tool == "ask_l2" || a.Tool == "ask_l3" || a.Tool == "ask_l4" || a.Tool == "teda_ask_user"
	case "intervention":
		return a.Tool == "side-talk"
	default:
		return false
	}
}

func (f Fact) link(ctx context.Context, tx *sql.Tx) error {
	switch {
	case f.Handling != nil:
		if err := claim(ctx, tx, f, "root", f.Handling.IssueID); err != nil {
			return err
		}
		return registerHandling(ctx, tx, f, *f.Handling)
	case f.Delegation != nil:
		d := f.Delegation
		return claim(ctx, tx, f, "delegation", d.TaskID, d.FromLayer, d.ToLayer)
	case f.Decision != nil:
		return f.linkDecision(ctx, tx)
	case f.Ask != nil:
		return f.linkAsk(ctx, tx)
	case f.Transfer != nil:
		return f.linkTransfer(ctx, tx)
	default:
		d := f.Disposition
		if _, err := f.handling(ctx, tx, d.HandlingID); err != nil {
			return err
		}
		return claim(ctx, tx, f, "terminal", d.HandlingID)
	}
}

func registerHandling(ctx context.Context, tx *sql.Tx, f Fact, h Handling) error {
	binding, found, err := claimed(ctx, tx, "bsp", h.BSPID, h.BSPRevision)
	if err != nil {
		return err
	}
	if found {
		var first *Handling
		if binding.Handling != nil {
			first = binding.Handling
		} else {
			first = &binding.Transfer.Receiver
		}
		if first.Industry != h.Industry {
			return ErrConflict
		}
	} else if err := claim(ctx, tx, f, "bsp", h.BSPID, h.BSPRevision); err != nil {
		return err
	}
	return claim(ctx, tx, f, "handling", h.ID)
}

func (f Fact) handling(ctx context.Context, tx *sql.Tx, id string) (Handling, error) {
	receipt, found, err := claimed(ctx, tx, "handling", id)
	if err != nil {
		return Handling{}, err
	}
	if !found || f.At.Before(receipt.At) {
		return Handling{}, ErrConflict
	}
	h := receipt.Handling
	if h == nil {
		h = &receipt.Transfer.Receiver
	}
	if h.UserDecision {
		return Handling{}, ErrConflict
	}
	return *h, nil
}

func (f Fact) linkTransfer(ctx context.Context, tx *sql.Tx) error {
	t := f.Transfer
	h, err := f.handling(ctx, tx, t.FromID)
	if err != nil {
		return err
	}
	r := t.Receiver
	if r.Layer <= h.Layer || r.IssueID != h.IssueID || r.GoalRevision != h.GoalRevision ||
		r.Category != h.Category || r.Industry != h.Industry || r.BSPID != h.BSPID || r.BSPRevision != h.BSPRevision {
		return ErrConflict
	}
	if err := f.linkLocalOffer(ctx, tx, h); err != nil {
		return err
	}
	if err := claim(ctx, tx, f, "terminal", h.ID); err != nil {
		return err
	}
	return registerHandling(ctx, tx, f, r)
}

func (f Fact) linkLocalOffer(ctx context.Context, tx *sql.Tx, source Handling) error {
	offer := f.Transfer.LocalOffer
	if offer == nil {
		return nil
	}
	delivery, found, err := storedFact(ctx, tx, "SELECT payload FROM receipts WHERE id=?", "ask-sent-"+offer.CommandID)
	if err != nil {
		return err
	}
	proof := AskSourceProof(source.ID, source.TaskID, source.ActorID, source.ActorVersion, source.GoalRevision)
	if !found || delivery.Ask == nil || delivery.Ask.Phase != "sent" ||
		delivery.Ask.HandlingID != source.ID || delivery.Ask.SourceProof != proof ||
		delivery.Ask.Tool != "ask_"+strings.ToLower(f.Transfer.Receiver.Layer) ||
		delivery.Ask.CommandID != offer.CommandID || delivery.Ask.TargetRef != offer.TargetRef || f.At.Before(delivery.At) {
		return ErrConflict
	}
	prior, _, err := claimed(ctx, tx, "handling", source.ID)
	if err != nil {
		return err
	}
	if prior.Transfer != nil && prior.Transfer.LocalOffer != nil {
		upstream := prior.Transfer.LocalOffer
		if upstream.PermissionScope != offer.PermissionScope || upstream.RemainingSteps < offer.RemainingSteps {
			return ErrConflict
		}
	}
	return nil
}

func (f Fact) linkDecision(ctx context.Context, tx *sql.Tx) error {
	d := f.Decision
	h, err := f.handling(ctx, tx, d.HandlingID)
	if err != nil {
		return err
	}
	if !scored(h.Layer) || (d.Type != "" && h.Layer != "L4") {
		return ErrInvalid
	}
	point, found, err := claimed(ctx, tx, "point", d.HandlingID, d.PointID)
	if err != nil {
		return err
	}
	if found {
		if point.Decision.Type != d.Type {
			return ErrConflict
		}
	} else if err := claim(ctx, tx, f, "point", d.HandlingID, d.PointID); err != nil {
		return err
	}
	return claim(ctx, tx, f, "rating", d.HandlingID, d.PointID, strconv.Itoa(d.Order))
}

func (f Fact) linkAsk(ctx context.Context, tx *sql.Tx) error {
	a := f.Ask
	h, err := f.handling(ctx, tx, a.HandlingID)
	if err != nil {
		return err
	}
	if a.SourceProof != "" && a.SourceProof != AskSourceProof(h.ID, h.TaskID, h.ActorID, h.ActorVersion, h.GoalRevision) {
		return ErrDenied
	}
	if a.Phase == "intervention" {
		return nil
	}
	key := []string{"ask", a.HandlingID, a.Tool, a.TargetRef, a.CommandID}
	start, found, err := claimed(ctx, tx, key...)
	if err != nil {
		return err
	}
	if a.Phase == "entry" {
		if !found {
			return claim(ctx, tx, f, key...)
		}
		return nil
	}
	if !found || f.At.Before(start.At) {
		return ErrConflict
	}
	return nil
}
