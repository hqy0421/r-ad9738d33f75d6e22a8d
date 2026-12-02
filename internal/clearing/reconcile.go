package clearing

import "maps"

type Reconciliation struct {
	Cycle      string     `json:"cycle"`
	Opening    Allocation `json:"opening"`
	Activity   Allocation `json:"activity"`
	Closing    Allocation `json:"closing"`
	Difference Allocation `json:"difference"`
}

// Reconcile compares the cycle's stated activity with its itemized postings.
func Reconcile(history []Snapshot) Reconciliation {
	last := history[len(history)-1]
	r := Reconciliation{
		Cycle: last.Cycle, Opening: make(Allocation), Activity: maps.Clone(last.Totals),
		Closing: make(Allocation), Difference: make(Allocation),
	}
	for _, snapshot := range history[:len(history)-1] {
		add(r.Opening, snapshot.Totals)
	}
	add(r.Closing, r.Opening)
	add(r.Closing, r.Activity)

	for _, posting := range last.Postings {
		add(r.Difference, posting.Delta)
	}
	for carrier, amount := range r.Activity {
		r.Difference[carrier] -= amount
		if r.Difference[carrier] == 0 {
			delete(r.Difference, carrier)
		}
	}
	return r
}
