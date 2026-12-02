package refund

import (
	"errors"
	"fmt"
)

// Sentinel errors let the HTTP layer map domain failures to status codes
// without matching on message text.
var (
	// ErrConflict means a voucher ID is reused with a different payload.
	ErrConflict = errors.New("refund voucher id conflicts with stored evidence")
	// ErrOverCap means cumulative refunds for the journey would exceed the
	// original first-swipe receipt.
	ErrOverCap = errors.New("cumulative refunds exceed the original receipt")
	// ErrUnknownJourney means the referenced original first swipe is absent
	// or is not a positive-paid board.
	ErrUnknownJourney = errors.New("refund journey has no original paid first swipe")
)

// CommitOutcome reports whether a voucher created a new record and the
// canonical stored voucher (UTC normalized).
type CommitOutcome struct {
	Added   bool
	Voucher Voucher
}

// CheckCap enforces the rule that partial refunds accumulated for a journey
// never exceed its original receipt. It considers only vouchers already in
// index; the caller passes the candidate amount separately.
func CheckCap(index map[string]Voucher, journeyID string, amount, originalPaid int64) error {
	used := Total(index, journeyID)
	if used+amount > originalPaid {
		return fmt.Errorf("%w: journey %s already refunded %d of %d cents; requested %d (remaining %d)",
			ErrOverCap, journeyID, used, originalPaid, amount, max0(originalPaid-used))
	}
	return nil
}

func max0(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// Commit applies a voucher to index using the original first-swipe receipt as
// the cap. The same voucher ID with identical content is an idempotent replay
// (Added=false, no mutation beyond returning the stored record). A reused ID
// with different content returns ErrConflict. A candidate whose cumulative
// total would pass originalPaid returns ErrOverCap.
func Commit(index map[string]Voucher, v Voucher, originalPaid int64) (CommitOutcome, error) {
	if err := v.Validate(); err != nil {
		return CommitOutcome{}, err
	}
	v = v.Normalize()
	if old, exists := index[v.ID]; exists {
		if old.Normalize() != v {
			return CommitOutcome{}, fmt.Errorf("%w: %q", ErrConflict, v.ID)
		}
		return CommitOutcome{Added: false, Voucher: old}, nil
	}
	if originalPaid <= 0 {
		return CommitOutcome{}, fmt.Errorf("%w: %s", ErrUnknownJourney, v.JourneyID)
	}
	if err := CheckCap(index, v.JourneyID, v.Amount, originalPaid); err != nil {
		return CommitOutcome{}, err
	}
	index[v.ID] = v
	return CommitOutcome{Added: true, Voucher: v}, nil
}
