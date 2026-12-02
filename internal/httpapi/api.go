// Package httpapi exposes the operating desk and clearing desk endpoints.
package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"time"

	"fareweave/internal/catalog"
	"fareweave/internal/clearing"
	"fareweave/internal/events"
	"fareweave/internal/journey"
	"fareweave/internal/ledger"
)

type API struct {
	store *ledger.Store
	now   func() time.Time
}

func New(store *ledger.Store, now func() time.Time) http.Handler {
	a := &API{store: store, now: now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /catalog", a.getCatalog)
	mux.HandleFunc("PUT /catalog/aliases", a.putAlias)
	mux.HandleFunc("PUT /catalog/runs", a.putRun)
	mux.HandleFunc("POST /taps", a.addTap)
	mux.HandleFunc("GET /taps/{id}", a.getTap)
	mux.HandleFunc("GET /journeys/{card}", a.journeys)
	mux.HandleFunc("POST /journeys/{journeyID}/refunds", a.addJourneyRefund)
	mux.HandleFunc("GET /journeys/{journeyID}/refunds", a.listJourneyRefunds)
	mux.HandleFunc("POST /refunds", a.addRefund)
	mux.HandleFunc("GET /refunds", a.listRefunds)
	mux.HandleFunc("GET /refunds/{id}", a.getRefund)
	mux.HandleFunc("GET /cycles", a.cycles)
	mux.HandleFunc("GET /cycles/{cycle}/preview", a.preview)
	mux.HandleFunc("POST /cycles/{cycle}/close", a.closeCycle)
	mux.HandleFunc("GET /cycles/{cycle}", a.closedCycle)
	mux.HandleFunc("GET /cycles/{cycle}/reconciliation", a.reconciliation)
	return mux
}

type problem struct {
	status int
	detail string
}

func (e problem) Error() string { return e.detail }

func reject(w http.ResponseWriter, err error) {
	var p problem
	if errors.As(err, &p) {
		write(w, p.status, map[string]string{"error": p.detail})
		return
	}
	log.Printf("request failed: %v", err)
	write(w, http.StatusInternalServerError, map[string]string{"error": "ledger operation failed"})
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("write response: %v", err)
	}
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		reject(w, problem{http.StatusBadRequest, err.Error()})
		return false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		reject(w, problem{http.StatusBadRequest, "expected exactly one JSON value"})
		return false
	}
	return true
}

func (a *API) read(w http.ResponseWriter) (ledger.State, bool) {
	s, err := a.store.Read()
	if err != nil {
		reject(w, err)
	}
	return s, err == nil
}

func (a *API) update(w http.ResponseWriter, fn func(*ledger.State) (bool, error)) bool {
	if err := a.store.Update(fn); err != nil {
		reject(w, err)
		return false
	}
	return true
}

func (a *API) getCatalog(w http.ResponseWriter, _ *http.Request) {
	if s, ok := a.read(w); ok {
		write(w, http.StatusOK, s.Catalog)
	}
}

func (a *API) putAlias(w http.ResponseWriter, r *http.Request) {
	var alias catalog.Alias
	if !decode(w, r, &alias) {
		return
	}
	if a.update(w, func(s *ledger.State) (bool, error) {
		if err := s.Catalog.PutAlias(alias); err != nil {
			return false, problem{http.StatusBadRequest, err.Error()}
		}
		return true, nil
	}) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *API) putRun(w http.ResponseWriter, r *http.Request) {
	var run catalog.Run
	if !decode(w, r, &run) {
		return
	}
	if a.update(w, func(s *ledger.State) (bool, error) {
		if err := s.Catalog.PutRun(run); err != nil {
			return false, problem{http.StatusBadRequest, err.Error()}
		}
		return true, nil
	}) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *API) addTap(w http.ResponseWriter, r *http.Request) {
	var tap events.Tap
	if !decode(w, r, &tap) {
		return
	}
	if err := tap.Validate(); err != nil {
		reject(w, problem{http.StatusBadRequest, err.Error()})
		return
	}
	var assignment events.Assignment
	var added bool
	if !a.update(w, func(s *ledger.State) (bool, error) {
		var err error
		added, err = events.Add(s.Taps, tap)
		if err != nil {
			return false, problem{http.StatusConflict, err.Error()}
		}
		assignment = events.Assign(s.Catalog, s.Taps[tap.ID])
		return added, nil
	}) {
		return
	}
	status := http.StatusOK
	if added {
		status = http.StatusCreated
	}
	write(w, status, assignment)
}

func (a *API) getTap(w http.ResponseWriter, r *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	tap, found := s.Taps[r.PathValue("id")]
	if !found {
		reject(w, problem{http.StatusNotFound, "tap not found"})
		return
	}
	write(w, http.StatusOK, events.Assign(s.Catalog, tap))
}

func (a *API) journeys(w http.ResponseWriter, r *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	rows := events.Ordered(s.Catalog, s.Taps, r.PathValue("card"))
	result := journey.Build(rows)
	write(w, http.StatusOK, journeyView{
		Journeys: enrichJourneys(result.Journeys, s.Refunds),
		Issues:   result.Issues,
	})
}

func (a *API) cycles(w http.ResponseWriter, _ *http.Request) {
	s, ok := a.read(w)
	if !ok {
		return
	}
	closed := make([]string, 0, len(s.Closed))
	for _, snapshot := range s.Closed {
		closed = append(closed, snapshot.Cycle)
	}
	write(w, http.StatusOK, struct {
		Open     string   `json:"open"`
		Closed   []string `json:"closed"`
		Revision uint64   `json:"revision"`
	}{clearing.OpenCycle(s.FirstCycle, s.Closed), closed, s.Revision})
}

func cycleOf(w http.ResponseWriter, r *http.Request) (string, bool) {
	cycle := r.PathValue("cycle")
	if !clearing.ValidCycle(cycle) {
		reject(w, problem{http.StatusBadRequest, "cycle must be YYYY-MM"})
		return "", false
	}
	return cycle, true
}

func buildReport(s ledger.State, cycle string) (clearing.Report, error) {
	rows := events.Ordered(s.Catalog, s.Taps, "")
	report, err := clearing.PreviewWithRefunds(s.FirstCycle, cycle, s.Revision, rows, s.Closed, s.Refunds)
	if errors.Is(err, clearing.ErrOutOfSequence) {
		return report, problem{http.StatusConflict, err.Error()}
	}
	return report, err
}

func (a *API) preview(w http.ResponseWriter, r *http.Request) {
	cycle, valid := cycleOf(w, r)
	if !valid {
		return
	}
	s, ok := a.read(w)
	if !ok {
		return
	}
	report, err := buildReport(s, cycle)
	if err != nil {
		reject(w, err)
		return
	}
	write(w, http.StatusOK, report)
}

func (a *API) closeCycle(w http.ResponseWriter, r *http.Request) {
	cycle, valid := cycleOf(w, r)
	if !valid {
		return
	}
	var snapshot clearing.Snapshot
	if a.update(w, func(s *ledger.State) (bool, error) {
		if i := findCycle(s.Closed, cycle); i >= 0 {
			snapshot = s.Closed[i]
			return false, nil
		}
		report, err := buildReport(*s, cycle)
		if err != nil {
			return false, err
		}
		snapshot = clearing.Snapshot{Report: report, ClosedAt: a.now().UTC()}
		s.Closed = append(s.Closed, snapshot)
		return true, nil
	}) {
		write(w, http.StatusOK, snapshot)
	}
}

func findCycle(closed []clearing.Snapshot, cycle string) int {
	return slices.IndexFunc(closed, func(snapshot clearing.Snapshot) bool { return snapshot.Cycle == cycle })
}

func (a *API) getClosed(w http.ResponseWriter, r *http.Request) (ledger.State, int) {
	cycle, valid := cycleOf(w, r)
	if !valid {
		return ledger.State{}, -1
	}
	s, ok := a.read(w)
	if !ok {
		return ledger.State{}, -1
	}
	i := findCycle(s.Closed, cycle)
	if i < 0 {
		reject(w, problem{http.StatusNotFound, "closed cycle not found"})
	}
	return s, i
}

func (a *API) closedCycle(w http.ResponseWriter, r *http.Request) {
	if s, i := a.getClosed(w, r); i >= 0 {
		write(w, http.StatusOK, s.Closed[i])
	}
}

func (a *API) reconciliation(w http.ResponseWriter, r *http.Request) {
	if s, i := a.getClosed(w, r); i >= 0 {
		write(w, http.StatusOK, clearing.Reconcile(s.Closed[:i+1]))
	}
}
