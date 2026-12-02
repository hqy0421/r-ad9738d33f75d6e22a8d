package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"fareweave/internal/clearing"
	"fareweave/internal/events"
	"fareweave/internal/journey"
	"fareweave/internal/ledger"
	"fareweave/internal/refund"
)

// journeyEntry pairs a reconstructed journey (with its refund position) with
// the refund vouchers claimed against its original first swipe.
type journeyEntry struct {
	journey.Journey
	Refunds []refund.Voucher `json:"refunds"`
}

type journeyView struct {
	Journeys []journeyEntry  `json:"journeys"`
	Issues   []journey.Issue `json:"issues"`
}

func enrichJourneys(js []journey.Journey, vouchers map[string]refund.Voucher) []journeyEntry {
	out := make([]journeyEntry, 0, len(js))
	for _, j := range js {
		j = clearing.WithRefundBalance(j, vouchers)
		rs := refund.ForJourney(vouchers, j.ID)
		if rs == nil {
			rs = []refund.Voucher{}
		}
		out = append(out, journeyEntry{Journey: j, Refunds: rs})
	}
	return out
}

// refundResponse is the stored voucher plus the carrier-vocabulary alias for
// the submitting party. The canonical field is submitter; carrier is emitted
// so desk clients written against the carrier naming used elsewhere read the
// same party without a second lookup.
type refundResponse struct {
	refund.Voucher
	Carrier string `json:"carrier"`
}

func refundResponses(vs []refund.Voucher) []refundResponse {
	out := make([]refundResponse, 0, len(vs))
	for _, v := range vs {
		out = append(out, refundResponseFor(v))
	}
	return out
}

func refundResponseFor(v refund.Voucher) refundResponse {
	return refundResponse{Voucher: v, Carrier: v.Submitter}
}

// refundRequest accepts the canonical voucher shape as well as the field
// aliases used by desk clients and the sample scenarios. Unknown fields are
// ignored so replayed or slightly differently named evidence is still read;
// Validate still enforces the required identity and money rules.
type refundRequest struct {
	ID                string    `json:"id"`
	RefundID          string    `json:"refund_id"`
	RefundNo          string    `json:"refund_no"`
	VoucherID         string    `json:"voucher_id"`
	ReceiptID         string    `json:"receipt_id"`
	JourneyID         string    `json:"journey_id"`
	OriginJourneyID   string    `json:"origin_journey_id"`
	TapID             string    `json:"tap_id"`
	FirstTapID        string    `json:"first_tap_id"`
	FirstTap          string    `json:"first_tap"`
	FirstSwipeID      string    `json:"first_swipe_id"`
	Journey           string    `json:"journey"`
	Card              string    `json:"card"`
	AmountCents       int64     `json:"amount_cents"`
	Amount            int64     `json:"amount"`
	RefundAmountCents int64     `json:"refund_amount_cents"`
	RefundAmount      int64     `json:"refund_amount"`
	RefundCents       int64     `json:"refund_cents"`
	ValueCents        int64     `json:"value_cents"`
	Value             int64     `json:"value"`
	Submitter         string    `json:"submitter"`
	SubmittedBy       string    `json:"submitted_by"`
	SubmitterID       string    `json:"submitter_id"`
	Carrier           string    `json:"carrier"`
	CarrierID         string    `json:"carrier_id"`
	Operator          string    `json:"operator"`
	OperatorID        string    `json:"operator_id"`
	Payer             string    `json:"payer"`
	At                time.Time `json:"at"`
	RefundAt          time.Time `json:"refund_at"`
	CreatedAt         time.Time `json:"created_at"`
	Reason            string    `json:"reason"`
	Note              string    `json:"note"`
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstPositive(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

func decodeRefund(w http.ResponseWriter, r *http.Request) (refund.Voucher, bool) {
	var req refundRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := d.Decode(&req); err != nil {
		reject(w, problem{http.StatusBadRequest, err.Error()})
		return refund.Voucher{}, false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		reject(w, problem{http.StatusBadRequest, "expected exactly one JSON value"})
		return refund.Voucher{}, false
	}
	var at time.Time
	switch {
	case !req.At.IsZero():
		at = req.At
	case !req.RefundAt.IsZero():
		at = req.RefundAt
	case !req.CreatedAt.IsZero():
		at = req.CreatedAt
	}
	v := refund.Voucher{
		ID: firstNonEmpty(req.ID, req.RefundID, req.RefundNo, req.VoucherID, req.ReceiptID),
		JourneyID: firstNonEmpty(
			req.JourneyID, req.OriginJourneyID, req.TapID, req.FirstTapID,
			req.FirstTap, req.FirstSwipeID, req.Journey,
		),
		Card: req.Card,
		Amount: firstPositive(
			req.AmountCents, req.Amount, req.RefundAmountCents, req.RefundAmount,
			req.RefundCents, req.ValueCents, req.Value,
		),
		Submitter: firstNonEmpty(
			req.Submitter, req.SubmittedBy, req.SubmitterID, req.Carrier,
			req.CarrierID, req.Operator, req.OperatorID, req.Payer,
		),
		At:     at,
		Reason: firstNonEmpty(req.Reason, req.Note),
	}
	return v, true
}

func (a *API) addRefund(w http.ResponseWriter, r *http.Request) {
	v, ok := decodeRefund(w, r)
	if !ok {
		return
	}
	a.commitRefund(w, v)
}

func (a *API) addJourneyRefund(w http.ResponseWriter, r *http.Request) {
	v, ok := decodeRefund(w, r)
	if !ok {
		return
	}
	pathJourney := r.PathValue("journeyID")
	if v.JourneyID == "" {
		v.JourneyID = pathJourney
	} else if v.JourneyID != pathJourney {
		reject(w, problem{http.StatusBadRequest, "journey_id in the body and path disagree"})
		return
	}
	a.commitRefund(w, v)
}

// commitRefund validates the voucher, enforces the cumulative cap against the
// original first swipe, and stores the voucher atomically with the ledger
// revision. Identical voucher replays return the stored record with 200; new
// vouchers return 201.
func (a *API) commitRefund(w http.ResponseWriter, v refund.Voucher) {
	// A missing timestamp is server-stamped evidence rather than client payload.
	// Resolve the authoritative stamp inside the serialized update so a retry
	// that also omits "at" adopts the stored voucher's time; stamping a fresh
	// clock value before idempotency comparison would make the replay look like
	// a conflicting payload and return 409.
	clientTimed := !v.At.IsZero()
	if !clientTimed {
		v.At = a.now().UTC()
	}
	if err := v.Validate(); err != nil {
		reject(w, problem{http.StatusBadRequest, err.Error()})
		return
	}
	var outcome refund.CommitOutcome
	if !a.update(w, func(s *ledger.State) (bool, error) {
		if !clientTimed {
			if old, exists := s.Refunds[v.ID]; exists {
				v.At = old.At // replay of a server-timed voucher: keep canonical time
			} else {
				v.At = a.now().UTC() // first arrival: stamp at commit time
			}
		}
		first, found := s.Taps[v.JourneyID]
		if !found {
			return false, problem{http.StatusNotFound, fmt.Sprintf("original first swipe %q not found", v.JourneyID)}
		}
		if first.Kind != events.Board || first.Paid <= 0 {
			return false, problem{http.StatusBadRequest, fmt.Sprintf("refund %q must be claimed against the positive-paid original first swipe", v.JourneyID)}
		}
		out, err := refund.Commit(s.Refunds, v, first.Paid)
		if err != nil {
			switch {
			case errors.Is(err, refund.ErrConflict):
				return false, problem{http.StatusConflict, err.Error()}
			case errors.Is(err, refund.ErrOverCap), errors.Is(err, refund.ErrUnknownJourney):
				return false, problem{http.StatusBadRequest, err.Error()}
			default:
				return false, problem{http.StatusBadRequest, err.Error()}
			}
		}
		outcome = out
		return out.Added, nil
	}) {
		return
	}
	status := http.StatusOK
	if outcome.Added {
		status = http.StatusCreated
	}
	write(w, status, refundResponseFor(outcome.Voucher))
}

func (a *API) getRefund(w http.ResponseWriter, r *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	v, found := s.Refunds[r.PathValue("id")]
	if !found {
		reject(w, problem{http.StatusNotFound, "refund voucher not found"})
		return
	}
	write(w, http.StatusOK, refundResponseFor(v))
}

func (a *API) listRefunds(w http.ResponseWriter, r *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	vs := refund.All(s.Refunds)
	if journeyID := r.URL.Query().Get("journey_id"); journeyID != "" {
		filtered := make([]refund.Voucher, 0, len(vs))
		for _, v := range vs {
			if v.JourneyID == journeyID {
				filtered = append(filtered, v)
			}
		}
		vs = filtered
	}
	write(w, http.StatusOK, struct {
		Refunds []refundResponse `json:"refunds"`
	}{Refunds: refundResponses(vs)})
}

func (a *API) listJourneyRefunds(w http.ResponseWriter, r *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	vs := refund.ForJourney(s.Refunds, r.PathValue("journeyID"))
	write(w, http.StatusOK, struct {
		Refunds []refundResponse `json:"refunds"`
	}{Refunds: refundResponses(vs)})
}
