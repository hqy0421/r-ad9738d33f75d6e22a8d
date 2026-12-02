package refund_test

import (
	"errors"
	"testing"
	"time"

	"fareweave/internal/refund"
)

func rfTestVoucher(id, journey string, amount int64, at time.Time) refund.Voucher {
	return refund.Voucher{
		ID: id, JourneyID: journey, Amount: amount,
		Submitter: "desk-east", At: at,
	}
}

func TestAddReplayAndConflict(t *testing.T) {
	index := map[string]refund.Voucher{}
	at := time.Date(2026, 3, 3, 10, 0, 0, 0, time.FixedZone("+08", 8*3600))
	v := rfTestVoucher("rf-1", "north-board", 100, at)

	added, err := refund.Add(index, v)
	if err != nil || !added {
		t.Fatalf("first add: added=%v err=%v", added, err)
	}
	// The same payload with a non-UTC location is the same evidence.
	replay := v
	added, err = refund.Add(index, replay)
	if err != nil || added {
		t.Fatalf("identical replay: added=%v err=%v", added, err)
	}
	if len(index) != 1 {
		t.Fatalf("replay stored %d vouchers", len(index))
	}

	conflict := v
	conflict.Amount = 200
	_, err = refund.Add(index, conflict)
	if err == nil {
		t.Fatal("expected conflict error for reused id with different amount")
	}
	if got := index["rf-1"].Amount; got != 100 {
		t.Fatalf("conflicting payload mutated stored voucher: amount=%d", got)
	}
}

func TestValidateRejectsIncompleteVoucher(t *testing.T) {
	base := rfTestVoucher("rf", "j1", 10, time.Now())
	cases := map[string]func(*refund.Voucher){
		"missing id":        func(v *refund.Voucher) { v.ID = "" },
		"missing journey":   func(v *refund.Voucher) { v.JourneyID = "" },
		"missing submitter": func(v *refund.Voucher) { v.Submitter = "" },
		"missing time":      func(v *refund.Voucher) { v.At = time.Time{} },
		"zero amount":       func(v *refund.Voucher) { v.Amount = 0 },
		"negative amount":   func(v *refund.Voucher) { v.Amount = -1 },
		"too large":         func(v *refund.Voucher) { v.Amount = 1_000_001 },
	}
	for name, mutate := range cases {
		v := base
		mutate(&v)
		if err := v.Validate(); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
}

func TestCommitEnforcesCumulativeCapAndIdempotency(t *testing.T) {
	index := map[string]refund.Voucher{}
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	first, err := refund.Commit(index, rfTestVoucher("rf-a", "j1", 300, at), 500)
	if err != nil || !first.Added {
		t.Fatalf("commit rf-a: %+v err=%v", first, err)
	}
	// 300 + 250 > 500: the second partial refund must be rejected.
	_, err = refund.Commit(index, rfTestVoucher("rf-b", "j1", 250, at.Add(time.Hour)), 500)
	if !errors.Is(err, refund.ErrOverCap) {
		t.Fatalf("expected ErrOverCap, got %v", err)
	}
	if len(index) != 1 {
		t.Fatalf("rejected voucher was stored: %v", index)
	}
	// Exactly reaching the receipt is allowed.
	exact, err := refund.Commit(index, rfTestVoucher("rf-b", "j1", 200, at.Add(2*time.Hour)), 500)
	if err != nil || !exact.Added {
		t.Fatalf("commit rf-b exact cap: %+v err=%v", exact, err)
	}
	if got := refund.Total(index, "j1"); got != 500 {
		t.Fatalf("cumulative refund = %d, want 500", got)
	}

	// Replaying rf-a returns the stored record and adds nothing.
	replay, err := refund.Commit(index, rfTestVoucher("rf-a", "j1", 300, at), 500)
	if err != nil || replay.Added || replay.Voucher.Amount != 300 {
		t.Fatalf("replay outcome: %+v err=%v", replay, err)
	}
	if len(index) != 2 {
		t.Fatalf("replay changed voucher count to %d", len(index))
	}

	// A reused id with different content conflicts.
	_, err = refund.Commit(index, rfTestVoucher("rf-a", "j1", 301, at), 500)
	if !errors.Is(err, refund.ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}

	// A voucher for a journey with no positive receipt is rejected.
	_, err = refund.Commit(map[string]refund.Voucher{}, rfTestVoucher("rf-c", "j2", 10, at), 0)
	if !errors.Is(err, refund.ErrUnknownJourney) {
		t.Fatalf("expected ErrUnknownJourney, got %v", err)
	}
}

func TestForJourneySortedAndTotalsByJourney(t *testing.T) {
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	index := map[string]refund.Voucher{
		"rf-c": rfTestVoucher("rf-c", "j1", 10, at.Add(3*time.Hour)),
		"rf-a": rfTestVoucher("rf-a", "j1", 20, at),
		"rf-b": rfTestVoucher("rf-b", "j2", 30, at.Add(1*time.Hour)),
		"rf-d": rfTestVoucher("rf-d", "j1", 40, at.Add(2*time.Hour)),
	}
	got := refund.ForJourney(index, "j1")
	wantIDs := []string{"rf-a", "rf-d", "rf-c"}
	if len(got) != len(wantIDs) {
		t.Fatalf("j1 vouchers = %d, want %d", len(got), len(wantIDs))
	}
	for i, want := range wantIDs {
		if got[i].ID != want {
			t.Fatalf("order[%d] = %q, want %q (full: %+v)", i, got[i].ID, want, got)
		}
	}
	totals := refund.TotalsByJourney(index)
	if totals["j1"] != 70 || totals["j2"] != 30 {
		t.Fatalf("totals = %v", totals)
	}
	all := refund.All(index)
	if len(all) != 4 || all[0].ID != "rf-a" || all[3].ID != "rf-c" {
		t.Fatalf("All ordering wrong: %+v", all)
	}
}

func TestRemainingReceiptClamps(t *testing.T) {
	if got := refund.RemainingReceipt(500, 120); got != 380 {
		t.Fatalf("remaining = %d, want 380", got)
	}
	if got := refund.RemainingReceipt(100, 150); got != 0 {
		t.Fatalf("over-refunded remaining clamped to %d, want 0", got)
	}
}
