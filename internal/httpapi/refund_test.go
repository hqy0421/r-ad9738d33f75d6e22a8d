package httpapi_test

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"fareweave/internal/clearing"
	"fareweave/internal/httpapi"
	"fareweave/internal/journey"
	"fareweave/internal/refund"
)

// rfDo dispatches a request with an optional JSON body and returns the status
// and raw response without failing on an unexpected status.
func rfDo(t *testing.T, h http.Handler, method, path string, body any) (int, []byte) {
	t.Helper()
	var raw json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		raw = b
	}
	got := dispatch(h, step{Method: method, Path: path, Body: raw})
	return got.Code, got.Body.Bytes()
}

func rfWant(t *testing.T, h http.Handler, method, path string, body any, want int) []byte {
	t.Helper()
	code, payload := rfDo(t, h, method, path, body)
	if code != want {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, code, want, payload)
	}
	return payload
}

// rfJourneyCard is the enriched journey response: reconstructed journey fields
// plus the voucher list attached by the HTTP layer.
type rfJourneyCard struct {
	Journeys []struct {
		journey.Journey
		Refunds []refund.Voucher `json:"refunds"`
	} `json:"journeys"`
	Issues []journey.Issue `json:"issues"`
}

// TestWorkspaceRefundNetReallocationWithLateTap walks the month-end network:
// January closes on Alder's 500 before the late Alder alight; a refund is
// recorded while February is open; the supplementary alight then completes
// the 2:1 Alder/Birch weights. February must re-allocate the NET receipt.
// A second post-February refund lands as a March delta, and a post-March
// refund lands in the April open cycle while closed receipts stay frozen.
func TestWorkspaceRefundNetReallocationWithLateTap(t *testing.T) {
	file := filepath.Join(t.TempDir(), "refund-net.json")
	h := httpapi.New(open(t, file), fixedNow)
	steps := example(t)

	for _, s := range steps[:5] {
		request(t, h, s, http.StatusNoContent)
	}
	for _, s := range steps[5:8] { // north-board 500, south-board 0, south-alight
		request(t, h, s, http.StatusCreated)
	}
	janPreview := parse[clearing.Report](t, request(t, h, steps[8], http.StatusOK))
	check(t, "january preview totals", janPreview.Totals, clearing.Allocation{"alder": 500})
	janFrozen := request(t, h, steps[9], http.StatusOK) // close 2026-01

	// Refund 100 lodged by a non-carrier desk BEFORE the late alight arrives.
	rf1 := map[string]any{
		"id": "rf-1", "journey_id": "north-board", "card": "demo-42",
		"amount_cents": 100, "submitter": "desk-east",
		"at": "2026-02-02T09:00:00+08:00", "reason": "fare dispute",
	}
	rf1Body := rfWant(t, h, http.MethodPost, "/refunds", rf1, http.StatusCreated)
	rf1Stored := parse[refund.Voucher](t, rf1Body)
	check(t, "rf-1 id", rf1Stored.ID, "rf-1")
	check(t, "rf-1 journey", rf1Stored.JourneyID, "north-board")
	check(t, "rf-1 amount", rf1Stored.Amount, int64(100))
	check(t, "rf-1 submitter", rf1Stored.Submitter, "desk-east")
	var rf1Alias map[string]any
	if err := json.Unmarshal(rf1Body, &rf1Alias); err != nil {
		t.Fatal(err)
	}
	check(t, "rf-1 carrier alias echoes submitter", rf1Alias["carrier"], "desk-east")

	// Identical voucher replay is 200 with the same body and no second refund.
	rf1Replay := rfWant(t, h, http.MethodPost, "/refunds", rf1, http.StatusOK)
	check(t, "rf-1 replay body", string(rf1Replay), string(rf1Body))

	// Same voucher id, different amount is a conflict and leaves the original.
	if code, body := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-1", "journey_id": "north-board", "amount_cents": 200,
		"submitter": "desk-east", "at": "2026-02-02T09:00:00+08:00",
	}); code != http.StatusConflict {
		t.Fatalf("conflicting refund status %d, want 409: %s", code, body)
	}
	again := parse[refund.Voucher](t, rfWant(t, h, http.MethodGet, "/refunds/rf-1", nil, http.StatusOK))
	check(t, "conflict kept original amount", again.Amount, int64(100))

	// The late supplementary alight (补刷) completes Alder's leg to weight 2.
	request(t, h, steps[10], http.StatusCreated)
	request(t, h, steps[10], http.StatusOK) // identical tap replay

	card := parse[rfJourneyCard](t, request(t, h, steps[11], http.StatusOK))
	if len(card.Journeys) != 1 || len(card.Issues) != 0 {
		t.Fatalf("unexpected journey view: %+v issues=%+v", card.Journeys, card.Issues)
	}
	j := card.Journeys[0]
	check(t, "journey id", j.ID, "north-board")
	check(t, "leg weights after late tap", []int{j.Legs[0].Weight, j.Legs[1].Weight}, []int{2, 1})
	check(t, "original receipt stays visible", j.Paid, int64(500))
	check(t, "cumulative refunded", j.RefundedCents, int64(100))
	check(t, "net receipt", j.NetPaidCents, int64(400))
	check(t, "refund balance", j.RefundBalanceCents, int64(400))
	check(t, "journey refund vouchers", len(j.Refunds), 1)
	check(t, "journey refund id", j.Refunds[0].ID, "rf-1")

	// February recomputes shares from the NET 400 across weights 2:1.
	feb := parse[clearing.Report](t, request(t, h, steps[12], http.StatusOK))
	check(t, "february totals on net", feb.Totals, clearing.Allocation{"alder": -233, "birch": 133})
	if len(feb.Postings) != 1 {
		t.Fatalf("february postings: %+v", feb.Postings)
	}
	p := feb.Postings[0]
	check(t, "february origin", p.OriginCycle, "2026-01")
	check(t, "february original paid", p.OriginalPaidCents, int64(500))
	check(t, "february refunded", p.RefundedCents, int64(100))
	check(t, "february net", p.NetPaidCents, int64(400))
	check(t, "february target", p.Target, clearing.Allocation{"alder": 267, "birch": 133})
	check(t, "february previously posted", p.PreviouslyPaid, clearing.Allocation{"alder": 500})
	check(t, "february delta", p.Delta, clearing.Allocation{"alder": -233, "birch": 133})
	request(t, h, steps[13], http.StatusOK) // close 2026-02

	// Closed January receipt is byte-identical after refunds and late evidence.
	janGot := request(t, h, steps[14], http.StatusOK)
	check(t, "january receipt immutable", string(janGot), string(janFrozen))

	rec := parse[clearing.Reconciliation](t, request(t, h, steps[15], http.StatusOK))
	check(t, "february opening", rec.Opening, clearing.Allocation{"alder": 500})
	check(t, "february activity", rec.Activity, clearing.Allocation{"alder": -233, "birch": 133})
	check(t, "february closing", rec.Closing, clearing.Allocation{"alder": 267, "birch": 133})
	check(t, "february discrepancy", len(rec.Difference), 0)

	// Restart from the durable ledger and keep working on the reopened store.
	h = httpapi.New(open(t, file), fixedNow)
	janRestart := rfWant(t, h, http.MethodGet, "/cycles/2026-01", nil, http.StatusOK)
	check(t, "january receipt after restart", string(janRestart), string(janFrozen))
	rf1Restart := parse[refund.Voucher](t, rfWant(t, h, http.MethodGet, "/refunds/rf-1", nil, http.StatusOK))
	check(t, "refund survives restart", rf1Restart.Amount, int64(100))

	// Post-February refund submitted BY a receiving carrier (Birch): the
	// effect is still the net re-share, recorded as a March open-cycle delta.
	rf2 := map[string]any{
		"id": "rf-2", "journey_id": "north-board", "amount_cents": 150,
		"submitter": "birch", "at": "2026-03-03T10:00:00+08:00",
	}
	rfWant(t, h, http.MethodPost, "/refunds", rf2, http.StatusCreated)
	mar := parse[clearing.Report](t, request(t, h, steps[16], http.StatusOK)) // 2026-03 preview
	check(t, "march totals after second refund", mar.Totals, clearing.Allocation{"alder": -100, "birch": -50})
	mp := mar.Postings[0]
	check(t, "march refunded", mp.RefundedCents, int64(250))
	check(t, "march net", mp.NetPaidCents, int64(250))
	check(t, "march target", mp.Target, clearing.Allocation{"alder": 167, "birch": 83})
	check(t, "march previously posted", mp.PreviouslyPaid, clearing.Allocation{"alder": 267, "birch": 133})
	check(t, "march delta", mp.Delta, clearing.Allocation{"alder": -100, "birch": -50})

	cardMarch := parse[rfJourneyCard](t, rfWant(t, h, http.MethodGet, "/journeys/demo-42", nil, http.StatusOK))
	mj := cardMarch.Journeys[0]
	check(t, "march cumulative refunded", mj.RefundedCents, int64(250))
	check(t, "march refund balance", mj.RefundBalanceCents, int64(250))
	check(t, "march voucher count", len(mj.Refunds), 2)

	// 250 already refunded + 300 would exceed the 500 receipt: rejected.
	if code, body := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-3", "journey_id": "north-board", "amount_cents": 300,
		"submitter": "cedar", "at": "2026-03-04T10:00:00+08:00",
	}); code != http.StatusBadRequest {
		t.Fatalf("over-cap refund status %d, want 400: %s", code, body)
	}
	rfWant(t, h, http.MethodGet, "/refunds/rf-3", nil, http.StatusNotFound)
	cardAfterReject := parse[rfJourneyCard](t, rfWant(t, h, http.MethodGet, "/journeys/demo-42", nil, http.StatusOK))
	check(t, "rejected refund not counted", cardAfterReject.Journeys[0].RefundedCents, int64(250))

	// Replaying rf-2 never adds a third voucher or another delta.
	rfWant(t, h, http.MethodPost, "/refunds", rf2, http.StatusOK)
	marReplay := parse[clearing.Report](t, rfWant(t, h, http.MethodGet, "/cycles/2026-03/preview", nil, http.StatusOK))
	check(t, "march totals after replay", marReplay.Totals, clearing.Allocation{"alder": -100, "birch": -50})

	marFrozen := rfWant(t, h, http.MethodPost, "/cycles/2026-03/close", nil, http.StatusOK)
	marRec := parse[clearing.Reconciliation](t, rfWant(t, h, http.MethodGet, "/cycles/2026-03/reconciliation", nil, http.StatusOK))
	check(t, "march opening", marRec.Opening, clearing.Allocation{"alder": 267, "birch": 133})
	check(t, "march closing", marRec.Closing, clearing.Allocation{"alder": 167, "birch": 83})
	check(t, "march discrepancy", len(marRec.Difference), 0)

	// A refund after March is sealed records its difference only in the April
	// open cycle; the March receipt stays exactly as closed.
	rf4 := map[string]any{
		"id": "rf-4", "journey_id": "north-board", "amount_cents": 50,
		"submitter": "desk-east", "at": "2026-04-02T09:00:00+08:00",
	}
	rfWant(t, h, http.MethodPost, "/refunds", rf4, http.StatusCreated)
	apr := parse[clearing.Report](t, rfWant(t, h, http.MethodGet, "/cycles/2026-04/preview", nil, http.StatusOK))
	check(t, "april delta after post-close refund", apr.Totals, clearing.Allocation{"alder": -34, "birch": -16})
	marGot := rfWant(t, h, http.MethodGet, "/cycles/2026-03", nil, http.StatusOK)
	check(t, "march receipt immutable after april refund", string(marGot), string(marFrozen))
}

// TestWorkspaceRefundCapRoutesAliases covers the cumulative cap, the nested
// journey route, field-name aliases, list/get reads and restart persistence.
func TestWorkspaceRefundCapRoutesAliasesAndPersistence(t *testing.T) {
	file := filepath.Join(t.TempDir(), "refund-cap.json")
	store := open(t, file)
	h := httpapi.New(store, fixedNow)

	rfWant(t, h, http.MethodPut, "/catalog/aliases", map[string]any{
		"code": "dock-n", "stop": "north", "from": "2025-01-01T00:00:00+08:00",
	}, http.StatusNoContent)
	rfWant(t, h, http.MethodPut, "/catalog/runs", map[string]any{
		"id": "A-0131", "route": "N7", "carrier": "alder", "vehicle": "N27",
		"start": "2026-02-01T03:20:00+08:00", "end": "2026-02-01T04:00:00+08:00",
		"stops": []string{"north", "quay", "junction"},
	}, http.StatusNoContent)
	rfWant(t, h, http.MethodPost, "/taps", map[string]any{
		"id": "north-board", "card": "cap-card", "run_id": "A-0131",
		"vehicle": "N27", "reader": "N27-front", "code": "dock-n",
		"at": "2026-02-01T03:32:00+08:00", "kind": "board", "paid_cents": 500,
	}, http.StatusCreated)
	rfWant(t, h, http.MethodPost, "/cycles/2026-01/close", nil, http.StatusOK)

	// Nested route claims the refund against the path journey.
	nestedBody := map[string]any{
		"id": "rf-nested", "amount_cents": 100, "submitter": "desk-east",
		"at": "2026-02-05T09:00:00+08:00",
	}
	nestedPayload := rfWant(t, h, http.MethodPost, "/journeys/north-board/refunds", nestedBody, http.StatusCreated)
	nested := parse[refund.Voucher](t, nestedPayload)
	check(t, "nested route journey", nested.JourneyID, "north-board")
	var nestedAlias map[string]any
	_ = json.Unmarshal(nestedPayload, &nestedAlias)
	check(t, "nested carrier alias", nestedAlias["carrier"], "desk-east")

	// Body/path journey disagreement is rejected.
	if code, body := rfDo(t, h, http.MethodPost, "/journeys/north-board/refunds", map[string]any{
		"id": "rf-mismatch", "journey_id": "someone-else", "amount_cents": 10,
		"submitter": "x", "at": "2026-02-05T10:00:00+08:00",
	}); code != http.StatusBadRequest {
		t.Fatalf("path/body mismatch status %d want 400: %s", code, body)
	}

	// Alternate field names (refund_id/journey/amount/carrier) are accepted.
	aliasPayload := rfWant(t, h, http.MethodPost, "/refunds", map[string]any{
		"refund_id": "rf-alias", "journey": "north-board", "amount": 50,
		"carrier": "cedar", "at": "2026-02-06T09:00:00+08:00",
	}, http.StatusCreated)
	alias := parse[refund.Voucher](t, aliasPayload)
	check(t, "alias id", alias.ID, "rf-alias")
	check(t, "alias journey", alias.JourneyID, "north-board")
	check(t, "alias amount", alias.Amount, int64(50))
	check(t, "alias submitter mapped from carrier", alias.Submitter, "cedar")

	// 150 used; 300 more is fine (450 total).
	rfWant(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-300", "journey_id": "north-board", "amount_cents": 300,
		"submitter": "alder", "at": "2026-02-07T09:00:00+08:00",
	}, http.StatusCreated)
	// 450 + 100 > 500 rejected.
	if code, body := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-bad-cap", "journey_id": "north-board", "amount_cents": 100,
		"submitter": "alder", "at": "2026-02-08T09:00:00+08:00",
	}); code != http.StatusBadRequest {
		t.Fatalf("cap violation status %d want 400: %s", code, body)
	}
	// Exactly reaching 500 is accepted.
	rfWant(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-50", "journey_id": "north-board", "amount_cents": 50,
		"submitter": "birch", "at": "2026-02-08T10:00:00+08:00",
	}, http.StatusCreated)

	// Unknown original first swipe -> 404.
	if code, body := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-ghost", "journey_id": "ghost-tap", "amount_cents": 10,
		"submitter": "x", "at": "2026-02-09T09:00:00+08:00",
	}); code != http.StatusNotFound {
		t.Fatalf("unknown journey status %d want 404: %s", code, body)
	}

	// A later alight is not the original positive first swipe.
	rfWant(t, h, http.MethodPost, "/taps", map[string]any{
		"id": "north-alight", "card": "cap-card", "run_id": "A-0131",
		"vehicle": "N27", "reader": "N27-rear", "code": "dock-n",
		"at": "2026-02-01T03:55:00+08:00", "kind": "alight", "paid_cents": 0,
	}, http.StatusCreated)
	if code, body := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-alight-ref", "journey_id": "north-alight", "amount_cents": 10,
		"submitter": "x", "at": "2026-02-09T10:00:00+08:00",
	}); code != http.StatusBadRequest {
		t.Fatalf("refund against alight status %d want 400: %s", code, body)
	}

	// Malformed and invalid vouchers are 400.
	if got := dispatch(h, step{Method: http.MethodPost, Path: "/refunds", Body: json.RawMessage(`{"id": "rf-bad-json",`)}); got.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON status %d want 400", got.Code)
	}
	if code, _ := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-no-submitter", "journey_id": "north-board", "amount_cents": 10,
		"at": "2026-02-09T11:00:00+08:00",
	}); code != http.StatusBadRequest {
		t.Fatalf("missing submitter status %d want 400", code)
	}
	if code, _ := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-zero", "journey_id": "north-board", "amount_cents": 0,
		"submitter": "x", "at": "2026-02-09T12:00:00+08:00",
	}); code != http.StatusBadRequest {
		t.Fatalf("zero amount status %d want 400", code)
	}

	// Replay is byte-identical and does not move the ledger revision.
	cyclesBefore := parse[struct {
		Revision uint64 `json:"revision"`
	}](t, rfWant(t, h, http.MethodGet, "/cycles", nil, http.StatusOK))
	nestedReplay := rfWant(t, h, http.MethodPost, "/journeys/north-board/refunds", nestedBody, http.StatusOK)
	check(t, "nested replay bytes", string(nestedReplay), string(nestedPayload))
	cyclesAfterReplay := parse[struct {
		Revision uint64 `json:"revision"`
	}](t, rfWant(t, h, http.MethodGet, "/cycles", nil, http.StatusOK))
	check(t, "replay keeps revision", cyclesAfterReplay.Revision, cyclesBefore.Revision)

	if code, _ := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-nested", "journey_id": "north-board", "amount_cents": 101,
		"submitter": "desk-east", "at": "2026-02-05T09:00:00+08:00",
	}); code != http.StatusConflict {
		t.Fatalf("same-id conflict status %d want 409", code)
	}
	cyclesAfterConflict := parse[struct {
		Revision uint64 `json:"revision"`
	}](t, rfWant(t, h, http.MethodGet, "/cycles", nil, http.StatusOK))
	check(t, "conflict keeps revision", cyclesAfterConflict.Revision, cyclesBefore.Revision)

	// Reads: single, global list (time ordered), filtered list, nested list.
	one := parse[refund.Voucher](t, rfWant(t, h, http.MethodGet, "/refunds/rf-300", nil, http.StatusOK))
	check(t, "get refund amount", one.Amount, int64(300))
	rfWant(t, h, http.MethodGet, "/refunds/missing", nil, http.StatusNotFound)

	list := parse[struct {
		Refunds []refund.Voucher `json:"refunds"`
	}](t, rfWant(t, h, http.MethodGet, "/refunds", nil, http.StatusOK))
	if len(list.Refunds) != 4 {
		t.Fatalf("global refund list length = %d, want 4: %+v", len(list.Refunds), list.Refunds)
	}
	wantOrder := []string{"rf-nested", "rf-alias", "rf-300", "rf-50"}
	for i, wantID := range wantOrder {
		if list.Refunds[i].ID != wantID {
			t.Fatalf("list order[%d] = %q, want %q", i, list.Refunds[i].ID, wantID)
		}
	}
	filtered := parse[struct {
		Refunds []refund.Voucher `json:"refunds"`
	}](t, rfWant(t, h, http.MethodGet, "/refunds?journey_id=north-board", nil, http.StatusOK))
	check(t, "filtered list count", len(filtered.Refunds), 4)
	nestedList := parse[struct {
		Refunds []refund.Voucher `json:"refunds"`
	}](t, rfWant(t, h, http.MethodGet, "/journeys/north-board/refunds", nil, http.StatusOK))
	check(t, "nested list count", len(nestedList.Refunds), 4)

	card := parse[rfJourneyCard](t, rfWant(t, h, http.MethodGet, "/journeys/cap-card", nil, http.StatusOK))
	if len(card.Journeys) != 1 {
		t.Fatalf("cap card journeys = %d", len(card.Journeys))
	}
	cj := card.Journeys[0]
	check(t, "cap journey paid", cj.Paid, int64(500))
	check(t, "cap journey refunded", cj.RefundedCents, int64(500))
	check(t, "cap journey net", cj.NetPaidCents, int64(0))
	check(t, "cap journey balance", cj.RefundBalanceCents, int64(0))
	check(t, "cap journey vouchers", len(cj.Refunds), 4)

	// The journey is fully refunded (net 0) and January was already frozen, so
	// the February posting reverses {alder:500}. The settlement metadata keys
	// must be present over JSON even when their value is zero (no omitempty).
	febRaw := rfWant(t, h, http.MethodGet, "/cycles/2026-02/preview", nil, http.StatusOK)
	var febWire struct {
		Postings []map[string]any `json:"postings"`
	}
	if err := json.Unmarshal(febRaw, &febWire); err != nil {
		t.Fatal(err)
	}
	if len(febWire.Postings) != 1 {
		t.Fatalf("february preview postings = %d, body: %s", len(febWire.Postings), febRaw)
	}
	wireInt := func(key string) int64 {
		value, ok := febWire.Postings[0][key]
		if !ok {
			t.Fatalf("february posting missing JSON key %q: %s", key, febRaw)
		}
		number, ok := value.(float64)
		if !ok {
			t.Fatalf("february posting %q has type %T", key, value)
		}
		return int64(number)
	}
	check(t, "wire original_paid_cents", wireInt("original_paid_cents"), int64(500))
	check(t, "wire refunded_cents", wireInt("refunded_cents"), int64(500))
	check(t, "wire net_paid_cents present as zero", wireInt("net_paid_cents"), int64(0))
	var febReport clearing.Report
	if err := json.Unmarshal(febRaw, &febReport); err != nil {
		t.Fatal(err)
	}
	check(t, "february full-refund delta", febReport.Postings[0].Delta, clearing.Allocation{"alder": -500})

	// Restart: the refund section round-trips through the durable ledger.
	h2 := httpapi.New(open(t, file), fixedNow)
	restarted := parse[struct {
		Refunds []refund.Voucher `json:"refunds"`
	}](t, rfWant(t, h2, http.MethodGet, "/refunds", nil, http.StatusOK))
	check(t, "refund count after restart", len(restarted.Refunds), 4)
	aliasAfter := parse[refund.Voucher](t, rfWant(t, h2, http.MethodGet, "/refunds/rf-alias", nil, http.StatusOK))
	check(t, "alias submitter after restart", aliasAfter.Submitter, "cedar")
}

// TestWorkspaceRefundReplayWithoutTimestamp locks the idempotency rule for
// vouchers whose payload omits "at". The server stamps the missing time, but a
// retry with the same omitted field must adopt the stored timestamp and return
// the stored record (200, byte-identical) even when the clock advances; a
// same-id payload change must still conflict.
func TestWorkspaceRefundReplayWithoutTimestamp(t *testing.T) {
	file := filepath.Join(t.TempDir(), "refund-noat.json")
	clockAt := time.Date(2026, 2, 10, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		now := clockAt
		clockAt = clockAt.Add(time.Second)
		return now
	}
	h := httpapi.New(open(t, file), clock)

	// The refund commit only needs the stored positive-paid first swipe; the
	// raw board tap is accepted without published catalog entries.
	rfWant(t, h, http.MethodPost, "/taps", map[string]any{
		"id": "nb-noat", "card": "noat-card", "run_id": "R1",
		"vehicle": "V1", "reader": "r1", "code": "c1",
		"at": "2026-02-01T08:00:00+08:00", "kind": "board", "paid_cents": 500,
	}, http.StatusCreated)

	noAt := map[string]any{
		"id": "rf-noat", "journey_id": "nb-noat",
		"amount_cents": 10, "submitter": "desk-east",
	}
	first := rfWant(t, h, http.MethodPost, "/refunds", noAt, http.StatusCreated)
	if parse[refund.Voucher](t, first).At.IsZero() {
		t.Fatal("server must stamp a missing refund time")
	}
	replay := rfWant(t, h, http.MethodPost, "/refunds", noAt, http.StatusOK)
	check(t, "omitted-at replay body identical", string(replay), string(first))

	// A changed amount under the same id is still a conflict; adopting the
	// stored time must not mask a genuine payload difference.
	if code, body := rfDo(t, h, http.MethodPost, "/refunds", map[string]any{
		"id": "rf-noat", "journey_id": "nb-noat",
		"amount_cents": 20, "submitter": "desk-east",
	}); code != http.StatusConflict {
		t.Fatalf("omitted-at conflicting replay status %d want 409: %s", code, body)
	}

	// The nested journey route shares the same server-time idempotency rule.
	nestedNoAt := map[string]any{
		"id": "rf-nested-noat", "amount_cents": 20, "submitter": "desk-west",
	}
	nestedFirst := rfWant(t, h, http.MethodPost, "/journeys/nb-noat/refunds", nestedNoAt, http.StatusCreated)
	nestedReplay := rfWant(t, h, http.MethodPost, "/journeys/nb-noat/refunds", nestedNoAt, http.StatusOK)
	check(t, "nested omitted-at replay body identical", string(nestedReplay), string(nestedFirst))

	// The server-stamped record survives a restart and reads back byte-identical.
	h2 := httpapi.New(open(t, file), clock)
	afterRestart := rfWant(t, h2, http.MethodGet, "/refunds/rf-noat", nil, http.StatusOK)
	check(t, "omitted-at voucher after restart", string(afterRestart), string(first))
}
