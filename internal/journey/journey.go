// Package journey pairs taps and groups successive paid and transfer legs.
package journey

import (
	"time"

	"fareweave/internal/events"
)

const TransferWindow = 90 * time.Minute

type Leg struct {
	Board  events.Assignment  `json:"board"`
	Alight *events.Assignment `json:"alight,omitempty"`
	Weight int                `json:"weight"`
}

type Journey struct {
	ID         string    `json:"id"`
	Card       string    `json:"card"`
	FirstAt    time.Time `json:"first_at"`
	ServiceDay string    `json:"service_day"`
	// Paid is the original receipt from the positive first swipe (原首刷实收),
	// which refunds are claimed against. It never changes after the tap is stored.
	Paid int64 `json:"paid_cents"`
	// RefundedCents is the cumulative value of refund vouchers claimed against
	// this journey (分次累计), capped at Paid by the refund commit path.
	RefundedCents int64 `json:"refunded_cents"`
	// NetPaidCents is Paid minus RefundedCents: the net actual receipt that the
	// current qualified legs are re-allocated from.
	NetPaidCents int64 `json:"net_paid_cents"`
	// RefundBalanceCents is the still-refundable balance of the original
	// receipt, i.e. Paid minus RefundedCents (退款余额).
	RefundBalanceCents int64 `json:"refund_balance_cents"`
	Legs               []Leg `json:"legs"`
}

type Issue struct {
	TapID string `json:"tap_id"`
	Code  string `json:"code"`
}

type Result struct {
	Journeys []Journey `json:"journeys"`
	Issues   []Issue   `json:"issues"`
}

type cursor struct {
	index int
}

func Build(rows []events.Assignment) Result {
	result := Result{Journeys: []Journey{}, Issues: []Issue{}}
	cards := make(map[string]cursor)
	for _, row := range rows {
		if row.Issue != "" {
			result.addIssue(row.Tap.ID, row.Issue)
			continue
		}
		current, known := cards[row.Tap.Card]
		if row.Tap.Kind == events.Alight {
			if !known {
				result.addIssue(row.Tap.ID, "missing_board")
				continue
			}
			j := &result.Journeys[current.index]
			leg := &j.Legs[len(j.Legs)-1]
			switch {
			case leg.Alight != nil || leg.Board.Tap.RunID != row.Tap.RunID:
				result.addIssue(row.Tap.ID, "missing_board")
			case !row.Tap.At.After(leg.Board.Tap.At) || row.Position <= leg.Board.Position:
				result.addIssue(row.Tap.ID, "invalid_alight_order")
			default:
				leg.Alight = &row
				leg.Weight = row.Position - leg.Board.Position
			}
			continue
		}

		if row.Tap.Paid > 0 {
			cards[row.Tap.Card] = cursor{index: len(result.Journeys)}
			result.Journeys = append(result.Journeys, Journey{
				ID: row.Tap.ID, Card: row.Tap.Card, FirstAt: row.Tap.At,
				ServiceDay: row.ServiceDay, Paid: row.Tap.Paid,
				Legs: []Leg{{Board: row, Weight: 1}},
			})
			continue
		}
		if known {
			j := &result.Journeys[current.index]
			previous := j.Legs[len(j.Legs)-1]
			if previous.Alight != nil && previous.Alight.Stop == row.Stop &&
				row.Tap.At.Sub(j.FirstAt) <= TransferWindow {
				j.Legs = append(j.Legs, Leg{Board: row, Weight: 1})
				continue
			}
		}
		result.addIssue(row.Tap.ID, "unqualified_transfer")
	}
	for _, j := range result.Journeys {
		for _, leg := range j.Legs {
			if leg.Alight == nil {
				result.addIssue(leg.Board.Tap.ID, "missing_alight")
			}
		}
	}
	return result
}

func (r *Result) addIssue(tap, code string) {
	r.Issues = append(r.Issues, Issue{TapID: tap, Code: code})
}
