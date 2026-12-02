package clearing

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"fareweave/internal/events"
	"fareweave/internal/journey"
	"fareweave/internal/refund"
)

func rfLeg(carrier string, weight int) journey.Leg {
	return journey.Leg{Board: events.Assignment{Carrier: carrier}, Weight: weight}
}

func rfJourneyWithPaid(paid int64, legs ...journey.Leg) journey.Journey {
	return journey.Journey{ID: "north-board", Paid: paid, Legs: legs}
}

func rfCST(y int, mo time.Month, d, h, min int) time.Time {
	return time.Date(y, mo, d, h, min, 0, 0, time.FixedZone("UTC+8", 8*60*60))
}

// refundSampleRows is the month-end network after the late Alder alight and
// the zero-paid Birch transfer leg have both arrived: Alder weight 2
// (north->junction), Birch weight 1 (junction->south).
func refundSampleRows() []events.Assignment {
	boardA := events.Assignment{
		Tap:  events.Tap{ID: "north-board", Card: "card-1", RunID: "A-0131", At: rfCST(2026, 2, 1, 3, 32), Kind: events.Board, Paid: 500},
		Stop: "north", Position: 0, ServiceDay: "2026-01-31", Route: "N7", Carrier: "alder",
	}
	alightA := events.Assignment{
		Tap:  events.Tap{ID: "north-alight", Card: "card-1", RunID: "A-0131", At: rfCST(2026, 2, 1, 3, 55), Kind: events.Alight},
		Stop: "junction", Position: 2, ServiceDay: "2026-01-31", Route: "N7", Carrier: "alder",
	}
	boardB := events.Assignment{
		Tap:  events.Tap{ID: "south-board", Card: "card-1", RunID: "B-0201", At: rfCST(2026, 2, 1, 4, 8), Kind: events.Board, Paid: 0},
		Stop: "junction", Position: 0, ServiceDay: "2026-02-01", Route: "S4", Carrier: "birch",
	}
	alightB := events.Assignment{
		Tap:  events.Tap{ID: "south-alight", Card: "card-1", RunID: "B-0201", At: rfCST(2026, 2, 1, 4, 24), Kind: events.Alight},
		Stop: "south", Position: 1, ServiceDay: "2026-02-01", Route: "S4", Carrier: "birch",
	}
	return []events.Assignment{boardA, alightA, boardB, alightB}
}

func janClosedAlder500() []Snapshot {
	return []Snapshot{{
		Report: Report{
			Cycle:          "2026-01",
			SourceRevision: 1,
			Postings: []Posting{{
				JourneyID: "north-board", OriginCycle: "2026-01",
				PreviouslyPaid: Allocation{},
				Target:         Allocation{"alder": 500},
				Delta:          Allocation{"alder": 500},
			}},
			Totals: Allocation{"alder": 500},
		},
		ClosedAt: time.Date(2026, 2, 2, 3, 0, 0, 0, time.UTC),
	}}
}

func TestPreviewRefundReallocatesNetAcrossCurrentLegs(t *testing.T) {
	vouchers := map[string]refund.Voucher{
		"rf-1": {ID: "rf-1", JourneyID: "north-board", Amount: 100, Submitter: "desk-east",
			At: rfCST(2026, 2, 2, 9, 0)},
	}
	report, err := PreviewWithRefunds("2026-01", "2026-02", 3, refundSampleRows(), janClosedAlder500(), vouchers)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Issues) != 0 {
		t.Fatalf("unexpected issues: %+v", report.Issues)
	}
	if len(report.Postings) != 1 {
		t.Fatalf("postings = %d: %+v", len(report.Postings), report.Postings)
	}
	p := report.Postings[0]
	if p.JourneyID != "north-board" || p.OriginCycle != "2026-01" {
		t.Fatalf("identity/origin: %+v", p)
	}
	if p.OriginalPaidCents != 500 || p.RefundedCents != 100 || p.NetPaidCents != 400 {
		t.Fatalf("settlement metadata = %d/%d/%d", p.OriginalPaidCents, p.RefundedCents, p.NetPaidCents)
	}
	wantTarget := Allocation{"alder": 267, "birch": 133} // 400 split 2:1 with largest remainder
	if !reflect.DeepEqual(p.Target, wantTarget) {
		t.Fatalf("target = %v, want %v", p.Target, wantTarget)
	}
	wantPrev := Allocation{"alder": 500}
	if !reflect.DeepEqual(p.PreviouslyPaid, wantPrev) {
		t.Fatalf("previously = %v, want %v", p.PreviouslyPaid, wantPrev)
	}
	wantDelta := Allocation{"alder": -233, "birch": 133}
	if !reflect.DeepEqual(p.Delta, wantDelta) {
		t.Fatalf("delta = %v, want %v", p.Delta, wantDelta)
	}
	if !reflect.DeepEqual(report.Totals, wantDelta) {
		t.Fatalf("totals = %v, want %v", report.Totals, wantDelta)
	}
}

func TestPreviewRefundSubmitterDoesNotDriveAllocation(t *testing.T) {
	// The submitter is "cedar", a carrier with no leg on this journey (and not
	// even present in the catalog here). The net shares must still be computed
	// from the journey's qualified legs only.
	vouchers := map[string]refund.Voucher{
		"rf-cedar": {ID: "rf-cedar", JourneyID: "north-board", Amount: 100, Submitter: "cedar",
			At: rfCST(2026, 3, 4, 10, 0)},
	}
	report, err := PreviewWithRefunds("2026-01", "2026-02", 4, refundSampleRows(), janClosedAlder500(), vouchers)
	if err != nil {
		t.Fatal(err)
	}
	p := report.Postings[0]
	if _, hasCedar := p.Target["cedar"]; hasCedar {
		t.Fatalf("submitter cedar received an allocation: %v", p.Target)
	}
	wantTarget := Allocation{"alder": 267, "birch": 133}
	if !reflect.DeepEqual(p.Target, wantTarget) {
		t.Fatalf("target = %v, want %v", p.Target, wantTarget)
	}
}

func TestPreviewFullRefundReversesCumulativeInOpenCycle(t *testing.T) {
	vouchers := map[string]refund.Voucher{
		"rf-a": {ID: "rf-a", JourneyID: "north-board", Amount: 300, Submitter: "alder", At: rfCST(2026, 3, 2, 9, 0)},
		"rf-b": {ID: "rf-b", JourneyID: "north-board", Amount: 200, Submitter: "birch", At: rfCST(2026, 3, 3, 9, 0)},
	}
	// February has already posted the reweighted gross allocation.
	history := append(janClosedAlder500(), Snapshot{
		Report: Report{
			Cycle: "2026-02", Totals: Allocation{"alder": -167, "birch": 167},
			Postings: []Posting{{
				JourneyID: "north-board", OriginCycle: "2026-01",
				PreviouslyPaid: Allocation{"alder": 500},
				Target:         Allocation{"alder": 333, "birch": 167},
				Delta:          Allocation{"alder": -167, "birch": 167},
			}},
		},
		ClosedAt: time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC),
	})
	report, err := PreviewWithRefunds("2026-01", "2026-03", 5, refundSampleRows(), history, vouchers)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Postings) != 1 {
		t.Fatalf("postings = %+v", report.Postings)
	}
	p := report.Postings[0]
	if p.RefundedCents != 500 || p.NetPaidCents != 0 {
		t.Fatalf("metadata = refunded %d net %d", p.RefundedCents, p.NetPaidCents)
	}
	if len(p.Target) != 0 {
		t.Fatalf("full refund target must be empty, got %v", p.Target)
	}
	// Cumulative posted after February is alder 333 / birch 167; March must
	// reverse exactly those balances.
	wantDelta := Allocation{"alder": -333, "birch": -167}
	if !reflect.DeepEqual(p.Delta, wantDelta) {
		t.Fatalf("march delta = %v, want %v", p.Delta, wantDelta)
	}
}

func TestPreviewWithoutRefundsKeepsGrossReallocation(t *testing.T) {
	report, err := Preview("2026-01", "2026-02", 2, refundSampleRows(), janClosedAlder500())
	if err != nil {
		t.Fatal(err)
	}
	p := report.Postings[0]
	want := Allocation{"alder": -167, "birch": 167}
	if !reflect.DeepEqual(p.Delta, want) {
		t.Fatalf("gross delta = %v, want %v", p.Delta, want)
	}
	// The legacy entry point still reports the full original receipt as the
	// net basis when no vouchers exist.
	if p.OriginalPaidCents != 500 || p.RefundedCents != 0 || p.NetPaidCents != 500 {
		t.Fatalf("legacy settlement metadata = %d/%d/%d, want 500/0/500",
			p.OriginalPaidCents, p.RefundedCents, p.NetPaidCents)
	}
}

func TestPreviewWithRefundsStillEnforcesCycleSequence(t *testing.T) {
	_, err := PreviewWithRefunds("2026-01", "2026-03", 1, refundSampleRows(), janClosedAlder500(), nil)
	if !errors.Is(err, ErrOutOfSequence) {
		t.Fatalf("expected ErrOutOfSequence, got %v", err)
	}
}

func TestDivideNetUsesExplicitAmountAndCurrentWeights(t *testing.T) {
	j := rfJourneyWithPaid(500,
		rfLeg("alder", 2), rfLeg("birch", 1),
	)
	if got := DivideNet(j, 350); !reflect.DeepEqual(got, Allocation{"alder": 233, "birch": 117}) {
		t.Fatalf("DivideNet(350) = %v", got)
	}
}
