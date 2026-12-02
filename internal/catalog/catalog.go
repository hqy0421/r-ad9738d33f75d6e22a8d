// Package catalog resolves vehicle runs and reader station codes.
package catalog

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

var operatingZone = time.FixedZone("UTC+08", 8*60*60)

type Alias struct {
	Code string    `json:"code"`
	Stop string    `json:"stop"`
	From time.Time `json:"from"`
}

type Run struct {
	ID      string    `json:"id"`
	Route   string    `json:"route"`
	Carrier string    `json:"carrier"`
	Vehicle string    `json:"vehicle"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Stops   []string  `json:"stops"`
}

type Catalog struct {
	Aliases map[string][]Alias `json:"aliases"`
	Runs    map[string]Run     `json:"runs"`
}

func New() Catalog {
	return Catalog{Aliases: make(map[string][]Alias), Runs: make(map[string]Run)}
}

func ServiceDay(at time.Time) string {
	return at.In(operatingZone).Add(-4 * time.Hour).Format(time.DateOnly)
}

func (r Run) Position(stop string) int {
	return slices.Index(r.Stops, stop)
}

func (c *Catalog) PutAlias(a Alias) error {
	if a.Code == "" || a.Stop == "" || a.From.IsZero() {
		return errors.New("code, stop and effective time are required")
	}
	a.From = a.From.UTC()
	history := c.Aliases[a.Code]
	i := sort.Search(len(history), func(i int) bool { return !history[i].From.Before(a.From) })
	if i < len(history) && history[i].From.Equal(a.From) {
		history[i] = a
	} else {
		history = slices.Insert(history, i, a)
	}
	c.Aliases[a.Code] = history
	return nil
}

func (c Catalog) Resolve(code string, at time.Time) (string, bool) {
	history := c.Aliases[code]
	i := sort.Search(len(history), func(i int) bool { return history[i].From.After(at) })
	if i == 0 {
		return "", false
	}
	return history[i-1].Stop, true
}

func (c *Catalog) PutRun(r Run) error {
	if r.ID == "" || r.Route == "" || r.Carrier == "" || r.Vehicle == "" ||
		r.Start.IsZero() || !r.End.After(r.Start) || len(r.Stops) < 2 || len(r.Stops) > 500 {
		return errors.New("run requires identity, route, carrier, vehicle, increasing times and 2–500 stops")
	}
	seen := make(map[string]bool, len(r.Stops))
	for _, stop := range r.Stops {
		if stop == "" || seen[stop] {
			return fmt.Errorf("invalid or repeated stop %q", stop)
		}
		seen[stop] = true
	}
	r.Start, r.End = r.Start.UTC(), r.End.UTC()
	r.Stops = slices.Clone(r.Stops)
	c.Runs[r.ID] = r
	return nil
}
