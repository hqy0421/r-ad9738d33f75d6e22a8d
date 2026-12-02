package clearing

import (
	"fareweave/internal/journey"
	"fareweave/internal/refund"
)

// Refund is the clearing-package spelling of a refund voucher, so callers that
// already depend on clearing can use clearing.Refund without a new import.
type Refund = refund.Voucher

// RefundTotals maps journey ID to cumulative refunded cents.
func RefundTotals(vouchers map[string]refund.Voucher) map[string]int64 {
	return refund.TotalsByJourney(vouchers)
}

// WithRefundBalance returns a copy of j carrying the refund position derived
// from the ledger vouchers: RefundedCents, NetPaidCents and
// RefundBalanceCents (the still-refundable remainder of the original receipt).
// It is used by the journey inspection endpoint so the original receipt and
// refund balance remain visible after cycles have been closed.
func WithRefundBalance(j journey.Journey, vouchers map[string]refund.Voucher) journey.Journey {
	refundedCents := refund.Total(vouchers, j.ID)
	net := refund.RemainingReceipt(j.Paid, refundedCents)
	j.RefundedCents = refundedCents
	j.NetPaidCents = net
	j.RefundBalanceCents = net
	return j
}
