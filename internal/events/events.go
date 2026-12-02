// Package events retains source taps and assigns them to published runs.
package events

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"fareweave/internal/catalog"
)

type Kind string

const (
	Board  Kind = "board"
	Alight Kind = "alight"
)

type Tap struct {
	ID      string    `json:"id"`
	Card    string    `json:"card"`
	RunID   string    `json:"run_id"`
	Vehicle string    `json:"vehicle"`
	Reader  string    `json:"reader"`
	Code    string    `json:"code"`
	At      time.Time `json:"at"`
	Kind    Kind      `json:"kind"`
	Paid    int64     `json:"paid_cents"`
}

type Assignment struct {
	Tap        Tap    `json:"tap"`
	Stop       string `json:"stop,omitempty"`
	Position   int    `json:"position"`
	ServiceDay string `json:"service_day,omitempty"`
	Route      string `json:"route,omitempty"`
	Carrier    string `json:"carrier,omitempty"`
	Issue      string `json:"issue,omitempty"`
}

func (t Tap) Validate() error {
	if t.ID == "" || t.Card == "" || t.RunID == "" || t.Vehicle == "" ||
		t.Reader == "" || t.Code == "" || t.At.IsZero() {
		return fmt.Errorf("tap identity, card, run, vehicle, reader, code and time are required")
	}
	if t.Kind != Board && t.Kind != Alight {
		return fmt.Errorf("invalid tap kind %q", t.Kind)
	}
	if t.Paid < 0 || t.Paid > 1_000_000 || (t.Kind == Alight && t.Paid != 0) {
		return fmt.Errorf("invalid payment for %s tap", t.Kind)
	}
	return nil
}

// Add normalizes the occurrence time before comparing a retransmission.
func Add(index map[string]Tap, t Tap) (bool, error) {
	if err := t.Validate(); err != nil {
		return false, err
	}
	t.At = t.At.UTC()
	if old, exists := index[t.ID]; exists {
		old.At = old.At.UTC()
		if old != t {
			return false, fmt.Errorf("tap %q conflicts with stored evidence", t.ID)
		}
		return false, nil
	}
	index[t.ID] = t
	return true, nil
}

func Assign(c catalog.Catalog, tap Tap) Assignment {
	a := Assignment{Tap: tap, Position: -1}
	run, found := c.Runs[tap.RunID]
	if !found {
		a.Issue = "unknown_run"
		return a
	}
	a.ServiceDay = catalog.ServiceDay(run.Start)
	a.Route, a.Carrier = run.Route, run.Carrier
	switch {
	case tap.Vehicle != run.Vehicle:
		a.Issue = "vehicle_mismatch"
	case tap.At.Before(run.Start) || tap.At.After(run.End):
		a.Issue = "outside_run"
	default:
		stop, ok := c.Resolve(tap.Code, tap.At)
		if !ok {
			a.Issue = "unknown_stop_code"
			return a
		}
		a.Stop = stop
		a.Position = run.Position(stop)
		if a.Position == -1 {
			a.Issue = "stop_not_on_run"
		}
	}
	return a
}

// Ordered provides the same event order for card inspection and settlement.
func Ordered(c catalog.Catalog, taps map[string]Tap, card string) []Assignment {
	rows := make([]Assignment, 0)
	for _, t := range taps {
		if card == "" || t.Card == card {
			rows = append(rows, Assign(c, t))
		}
	}
	slices.SortFunc(rows, func(a, b Assignment) int {
		if cmp := a.Tap.At.Compare(b.Tap.At); cmp != 0 {
			return cmp
		}
		if a.Tap.Kind != b.Tap.Kind {
			if a.Tap.Kind == Alight {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Tap.ID, b.Tap.ID)
	})
	return rows
}
