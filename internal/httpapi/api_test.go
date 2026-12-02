package httpapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"fareweave/internal/catalog"
	"fareweave/internal/clearing"
	"fareweave/internal/events"
	"fareweave/internal/httpapi"
	"fareweave/internal/journey"
	"fareweave/internal/ledger"
)

type step struct {
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body"`
}

func example(t *testing.T) []step {
	t.Helper()
	raw, err := os.ReadFile("../../samples/month-end.json")
	if err != nil {
		t.Fatal(err)
	}
	var steps []step
	if err := json.Unmarshal(raw, &steps); err != nil {
		t.Fatal(err)
	}
	return steps
}

func open(t *testing.T, file string) *ledger.Store {
	t.Helper()
	s, err := ledger.Open(file, "2026-01")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func dispatch(h http.Handler, s step) *httptest.ResponseRecorder {
	got := httptest.NewRecorder()
	h.ServeHTTP(got, httptest.NewRequest(s.Method, s.Path, bytes.NewReader(s.Body)))
	return got
}

func request(t *testing.T, h http.Handler, s step, want int) []byte {
	t.Helper()
	got := dispatch(h, s)
	if got.Code != want {
		t.Fatalf("%s %s: status %d, want %d: %s", s.Method, s.Path, got.Code, want, got.Body)
	}
	return got.Body.Bytes()
}

func parse[T any](t *testing.T, payload []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(payload, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func check[T any](t *testing.T, field string, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", field, got, want)
	}
}

func fixedNow() time.Time {
	return time.Date(2026, 2, 2, 3, 0, 0, 0, time.UTC)
}

func TestMonthEndLateAlightAndRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	h := httpapi.New(open(t, file), fixedNow)
	steps := example(t)
	for _, s := range steps[:5] {
		request(t, h, s, http.StatusNoContent)
	}
	for _, s := range steps[5:8] {
		request(t, h, s, http.StatusCreated)
	}

	jan := parse[clearing.Report](t, request(t, h, steps[8], http.StatusOK))
	check(t, "January preview", jan.Totals, clearing.Allocation{"alder": 500})
	frozen := request(t, h, steps[9], http.StatusOK)
	check(t, "repeat close", string(request(t, h, steps[9], http.StatusOK)), string(frozen))

	h = httpapi.New(open(t, file), fixedNow)
	late := parse[events.Assignment](t, request(t, h, steps[10], http.StatusCreated))
	check(t, "late tap operating day", late.ServiceDay, "2026-01-31")
	check(t, "late tap position", late.Position, 2)
	request(t, h, steps[10], http.StatusOK)

	built := parse[journey.Result](t, request(t, h, steps[11], http.StatusOK))
	if len(built.Journeys) != 1 || len(built.Journeys[0].Legs) != 2 || len(built.Issues) != 0 {
		t.Fatalf("unexpected journey: %+v", built)
	}
	j := built.Journeys[0]
	check(t, "first tap", j.ID, "north-board")
	check(t, "leg weights", []int{j.Legs[0].Weight, j.Legs[1].Weight}, []int{2, 1})

	feb := parse[clearing.Report](t, request(t, h, steps[12], http.StatusOK))
	wantDelta := clearing.Allocation{"alder": -167, "birch": 167}
	check(t, "February preview", feb.Totals, wantDelta)
	if len(feb.Postings) != 1 {
		t.Fatalf("expected one difference posting: %+v", feb.Postings)
	}
	check(t, "difference origin", feb.Postings[0].OriginCycle, "2026-01")
	check(t, "difference target", feb.Postings[0].Target, clearing.Allocation{"alder": 333, "birch": 167})
	request(t, h, steps[13], http.StatusOK)

	h = httpapi.New(open(t, file), fixedNow)
	check(t, "immutable January", string(request(t, h, steps[14], http.StatusOK)), string(frozen))
	reconciled := parse[clearing.Reconciliation](t, request(t, h, steps[15], http.StatusOK))
	check(t, "February reconciliation", reconciled.Activity, wantDelta)
	check(t, "February opening", reconciled.Opening, clearing.Allocation{"alder": 500})
	check(t, "February closing", reconciled.Closing, clearing.Allocation{"alder": 333, "birch": 167})
	check(t, "February discrepancy", len(reconciled.Difference), 0)
	mar := parse[clearing.Report](t, request(t, h, steps[16], http.StatusOK))
	check(t, "March previously posted", len(mar.Postings), 0)
}

func TestCatalogCorrectionReplaysUnchangedTap(t *testing.T) {
	h := httpapi.New(open(t, filepath.Join(t.TempDir(), "state.json")), fixedNow)
	steps := example(t)
	for _, s := range steps[1:5] {
		request(t, h, s, http.StatusNoContent)
	}
	tap := parse[events.Assignment](t, request(t, h, steps[5], http.StatusCreated))
	check(t, "before correction", tap.Issue, "unknown_stop_code")
	before := parse[clearing.Report](t, request(t, h, steps[8], http.StatusOK))
	check(t, "before correction postings", len(before.Postings), 0)
	request(t, h, steps[0], http.StatusNoContent)
	inspect := step{Method: "GET", Path: "/taps/north-board"}
	corrected := parse[events.Assignment](t, request(t, h, inspect, http.StatusOK))
	check(t, "after correction raw tap", corrected.Tap, tap.Tap)
	check(t, "after correction stop", corrected.Stop, "north")
	run := parse[catalog.Run](t, steps[3].Body)
	run.Carrier = "cedar"
	payload, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	request(t, h, step{Method: "PUT", Path: "/catalog/runs", Body: payload}, http.StatusNoContent)
	after := parse[clearing.Report](t, request(t, h, steps[8], http.StatusOK))
	check(t, "after correction", after.Totals, clearing.Allocation{"cedar": 500})
}

func TestConflictingRetransmissionLeavesOriginal(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.json"))
	h := httpapi.New(s, fixedNow)
	original := example(t)[5]
	stored := request(t, h, original, http.StatusCreated)
	request(t, h, original, http.StatusOK)
	conflict := original
	conflict.Body = json.RawMessage(strings.Replace(string(original.Body), "500", "400", 1))
	request(t, h, conflict, http.StatusConflict)
	check(t, "stored evidence", string(request(t, h, step{Method: "GET", Path: "/taps/north-board"}, http.StatusOK)), string(stored))
	state, err := s.Read()
	if err != nil {
		t.Fatal(err)
	}
	check(t, "one durable mutation", state.Revision, uint64(1))
}

func TestConcurrentCloseIsSingleAndSequential(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	s := open(t, file)
	h := httpapi.New(s, fixedNow)
	request(t, h, step{Method: "POST", Path: "/cycles/2026-02/close"}, http.StatusConflict)

	closeJan := step{Method: "POST", Path: "/cycles/2026-01/close"}
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, 8)
	for i := range results {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index] = dispatch(h, closeJan)
		}(i)
	}
	wg.Wait()
	for _, got := range results {
		check(t, "close status", got.Code, http.StatusOK)
		check(t, "close receipt", got.Body.String(), results[0].Body.String())
	}
	state, err := open(t, file).Read()
	if err != nil {
		t.Fatal(err)
	}
	check(t, "one durable cycle", len(state.Closed), 1)
	check(t, "one durable mutation", state.Revision, uint64(1))
}
