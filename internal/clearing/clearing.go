// Package clearing builds immutable cycle postings from current journey evidence.
package clearing

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"fareweave/internal/catalog"
	"fareweave/internal/events"
	"fareweave/internal/journey"
	"fareweave/internal/refund"
)

var ErrOutOfSequence = errors.New("only the next open cycle can be previewed or closed")

type Allocation map[string]int64

type Posting struct {
	JourneyID   string `json:"journey_id"`
	OriginCycle string `json:"origin_cycle"`
	// OriginalPaidCents is the immutable first-swipe receipt the journey opened
	// with. RefundedCents is the cumulative refund vouchers claimed against it
	// at report time; NetPaidCents is the amount actually divided among legs.
	OriginalPaidCents int64      `json:"original_paid_cents"`
	RefundedCents     int64      `json:"refunded_cents"`
	NetPaidCents      int64      `json:"net_paid_cents"`
	PreviouslyPaid    Allocation `json:"previously_posted"`
	Target            Allocation `json:"target"`
	Delta             Allocation `json:"delta"`
}

type Report struct {
	Cycle          string          `json:"cycle"`
	SourceRevision uint64          `json:"source_revision"`
	Postings       []Posting       `json:"postings"`
	Totals         Allocation      `json:"totals"`
	Issues         []journey.Issue `json:"issues"`
}

type Snapshot struct {
	Report
	ClosedAt time.Time `json:"closed_at"`
}

func ValidCycle(cycle string) bool {
	t, err := time.Parse("2006-01", cycle)
	return err == nil && t.Year() > 0 && t.Year() < 9999 && t.Format("2006-01") == cycle
}

func NextCycle(cycle string) string {
	t, _ := time.Parse("2006-01", cycle)
	return t.AddDate(0, 1, 0).Format("2006-01")
}

func OpenCycle(first string, history []Snapshot) string {
	if len(history) == 0 {
		return first
	}
	return NextCycle(history[len(history)-1].Cycle)
}

type remainder struct {
	carrier string
	value   int64
}

// Divide allocates cents by carrier weight, resolving equal remainders by ID.
func Divide(j journey.Journey) Allocation {
	weights := make(Allocation)
	var totalWeight int64
	for _, leg := range j.Legs {
		weights[leg.Board.Carrier] += int64(leg.Weight)
		totalWeight += int64(leg.Weight)
	}
	target := make(Allocation, len(weights))
	if totalWeight == 0 {
		return target
	}
	var floor int64
	remainders := make([]remainder, 0, len(weights))
	for carrier, weight := range weights {
		product := j.Paid * weight
		cents := product / totalWeight
		if cents > 0 {
			target[carrier] = cents
		}
		floor += cents
		remainders = append(remainders, remainder{carrier, product % totalWeight})
	}
	slices.SortFunc(remainders, func(a, b remainder) int {
		if a.value > b.value {
			return -1
		}
		if a.value < b.value {
			return 1
		}
		return strings.Compare(a.carrier, b.carrier)
	})
	for i := int64(0); i < j.Paid-floor; i++ {
		target[remainders[i].carrier]++
	}
	return target
}

type entry struct {
	origin string
	paid   Allocation
}

func cumulative(history []Snapshot) map[string]entry {
	previous := make(map[string]entry)
	for _, snapshot := range history {
		for _, p := range snapshot.Postings {
			e, exists := previous[p.JourneyID]
			if !exists {
				e = entry{origin: p.OriginCycle, paid: make(Allocation)}
			}
			add(e.paid, p.Delta)
			previous[p.JourneyID] = e
		}
	}
	return previous
}

func add(to, from Allocation) {
	for carrier, amount := range from {
		to[carrier] += amount
		if to[carrier] == 0 {
			delete(to, carrier)
		}
	}
}

// Preview replays raw evidence that belongs to the requested or an earlier
// operating month, then subtracts the amounts already recorded in history.
// It is the refund-free entry point kept for callers that only have taps.
func Preview(first, cycle string, revision uint64, rows []events.Assignment, history []Snapshot) (Report, error) {
	return PreviewWithRefunds(first, cycle, revision, rows, history, nil)
}

// PreviewWithRefunds is Preview with the ledger's refund vouchers. Each
// journey's target is divided from its net receipt (original first-swipe paid
// minus cumulative refunds) using the currently qualified legs, so a refund
// that arrives together with late supplementary taps re-allocates the net
// amount once. The refund submitter is never used as an allocation carrier.
func PreviewWithRefunds(first, cycle string, revision uint64, rows []events.Assignment, history []Snapshot, vouchers map[string]refund.Voucher) (Report, error) {
	if !ValidCycle(cycle) {
		return Report{}, errors.New("cycle must be YYYY-MM")
	}
	if cycle != OpenCycle(first, history) {
		return Report{}, fmt.Errorf("%w: %s", ErrOutOfSequence, OpenCycle(first, history))
	}
	eligible := make([]events.Assignment, 0, len(rows))
	for _, row := range rows {
		day := row.ServiceDay
		if day == "" {
			day = catalog.ServiceDay(row.Tap.At)
		}
		if day[:7] <= cycle {
			eligible = append(eligible, row)
		}
	}
	built := journey.Build(eligible)
	report := Report{
		Cycle: cycle, SourceRevision: revision,
		Postings: []Posting{}, Totals: make(Allocation), Issues: built.Issues,
	}
	previous := cumulative(history)
	refunded := refund.TotalsByJourney(vouchers)
	for _, j := range built.Journeys {
		old, found := previous[j.ID]
		delete(previous, j.ID)
		// Once a journey is posted, its first accounting origin stays attached
		// even if today's catalog assigns a different operating month.
		if !found {
			old = entry{origin: j.ServiceDay[:7], paid: make(Allocation)}
		}
		paidBack := refunded[j.ID]
		net := refund.RemainingReceipt(j.Paid, paidBack)
		target := DivideNet(j, net)
		report.compareSettled(j.ID, old, target, j.Paid, paidBack, net)
	}
	for id, old := range previous {
		report.compare(id, old, make(Allocation))
	}
	slices.SortFunc(report.Postings, func(a, b Posting) int {
		return strings.Compare(a.JourneyID, b.JourneyID)
	})
	return report, nil
}

// DivideNet allocates an explicit net receipt across a journey's current legs.
// The journey's own Paid is ignored for the amount (but its legs and weights
// are used); callers pass Paid minus cumulative refunds.
func DivideNet(j journey.Journey, netPaid int64) Allocation {
	j.Paid = netPaid
	return Divide(j)
}

func (r *Report) compare(id string, old entry, target Allocation) {
	r.compareSettled(id, old, target, 0, 0, 0)
}

func (r *Report) compareSettled(id string, old entry, target Allocation, originalPaid, refundedCents, netPaid int64) {
	delta := maps.Clone(target)
	for carrier, amount := range old.paid {
		delta[carrier] -= amount
		if delta[carrier] == 0 {
			delete(delta, carrier)
		}
	}
	if len(delta) == 0 {
		return
	}
	r.Postings = append(r.Postings, Posting{
		JourneyID: id, OriginCycle: old.origin,
		OriginalPaidCents: originalPaid, RefundedCents: refundedCents, NetPaidCents: netPaid,
		PreviouslyPaid: old.paid, Target: target, Delta: delta,
	})
	add(r.Totals, delta)
}
