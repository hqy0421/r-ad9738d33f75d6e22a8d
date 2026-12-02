// Package refund records connecting-journey refund vouchers.
//
// A refund is always claimed against the journey opened by the original
// positive first swipe: the voucher's JourneyID is that first tap's ID (the
// same identifier used by journey.Journey.ID). Refunds never name a carrier
// share to deduct; the clearing layer recomputes the remaining net receipt
// across the journey's current qualified legs. The Submitter is the party that
// lodged the voucher and is audit metadata only - it may be a carrier that has
// no leg on the journey or a non-carrier desk.
package refund

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// Voucher is one refund evidence record. Its ID is the idempotency key:
// replaying the identical voucher returns the stored record, while the same
// ID with a different payload is a conflict.
type Voucher struct {
	ID        string    `json:"id"`
	JourneyID string    `json:"journey_id"`
	Card      string    `json:"card,omitempty"`
	Amount    int64     `json:"amount_cents"`
	Submitter string    `json:"submitter"`
	At        time.Time `json:"at"`
	Reason    string    `json:"reason,omitempty"`
}

// Refund is the domain name used by clearing-facing code and tests.
type Refund = Voucher

// Validate enforces the voucher identity and money rules. Amount is in integer
// cents and must be positive; the cumulative cap against the original receipt
// is enforced when the voucher is committed against the stored first swipe.
func (v Voucher) Validate() error {
	if v.ID == "" {
		return errors.New("refund id is required")
	}
	if v.JourneyID == "" {
		return errors.New("refund journey_id must reference the original first swipe")
	}
	if v.Submitter == "" {
		return errors.New("refund submitter is required")
	}
	if v.At.IsZero() {
		return errors.New("refund time is required")
	}
	if v.Amount <= 0 || v.Amount > 1_000_000 {
		return errors.New("refund amount_cents must be positive and at most 1,000,000")
	}
	return nil
}

// Normalize returns the voucher with its timestamp in UTC, matching the
// normalization applied to raw taps before replay comparison.
func (v Voucher) Normalize() Voucher {
	v.At = v.At.UTC()
	return v
}

// Add stores a new voucher in index. It returns added=false when the identical
// voucher ID already exists (an idempotent replay). A same-ID payload that
// differs is a conflict and is not stored.
func Add(index map[string]Voucher, v Voucher) (bool, error) {
	if err := v.Validate(); err != nil {
		return false, err
	}
	v = v.Normalize()
	if old, exists := index[v.ID]; exists {
		old = old.Normalize()
		if old != v {
			return false, fmt.Errorf("refund %q conflicts with stored voucher", v.ID)
		}
		return false, nil
	}
	index[v.ID] = v
	return true, nil
}

// Total returns the sum of every stored voucher claimed against journeyID.
func Total(index map[string]Voucher, journeyID string) int64 {
	var sum int64
	for _, v := range index {
		if v.JourneyID == journeyID {
			sum += v.Amount
		}
	}
	return sum
}

// TotalsByJourney aggregates refunded cents per journey identifier.
func TotalsByJourney(index map[string]Voucher) map[string]int64 {
	totals := make(map[string]int64)
	for _, v := range index {
		totals[v.JourneyID] += v.Amount
	}
	return totals
}

// ForJourney returns the journey's vouchers ordered by refund time and then ID,
// so audit output is stable across map iteration and process restarts.
func ForJourney(index map[string]Voucher, journeyID string) []Voucher {
	out := make([]Voucher, 0)
	for _, v := range index {
		if v.JourneyID == journeyID {
			out = append(out, v)
		}
	}
	Sort(out)
	return out
}

// All returns every voucher ordered by time and ID.
func All(index map[string]Voucher) []Voucher {
	out := make([]Voucher, 0, len(index))
	for _, v := range index {
		out = append(out, v)
	}
	Sort(out)
	return out
}

// Sort orders vouchers by occurrence time, then identifier.
func Sort(vs []Voucher) {
	slices.SortFunc(vs, func(a, b Voucher) int {
		if cmp := a.At.Compare(b.At); cmp != 0 {
			return cmp
		}
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
}

// RemainingReceipt is the original first-swipe receipt minus cumulative
// refunds, clamped at zero. Commit validation prevents negative totals; the
// clamp keeps reconstruction safe if evidence is ever edited out of band.
func RemainingReceipt(originalPaid, refunded int64) int64 {
	net := originalPaid - refunded
	if net < 0 {
		return 0
	}
	return net
}
