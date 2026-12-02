# FareWeave

FareWeave is a small HTTP service for a synthetic bus network. It keeps raw vehicle taps, assigns them to scheduled runs, reconstructs paid and free-transfer legs, records connecting-journey refunds, and posts cents owed to carriers. The checked-in service and its tests use synthetic data.

## Run

Go 1.23 or later is required. No third-party Go modules or external services are needed.

```sh
go build ./...
go test -count=1 ./...
go run ./cmd/fareweave -ledger var/demo.json -first-cycle 2026-01
```

With a fresh ledger, replay the example from another terminal using Python 3.

```sh
python3 samples/replay.py http://127.0.0.1:8080
```

The replay modifies and closes cycles in that ledger. Use a new path for each repetition. Restarting the server with the same path and first cycle restores its records. The refund scenario (including expected 409/400/404 steps) runs with `python3 samples/replay.py http://127.0.0.1:8080 refund.json` against its own fresh ledger.

## Operating desk

| Request | Effect |
| --- | --- |
| `GET /health` | Check service readiness. |
| `GET /catalog` | Read the alias history and current runs. |
| `PUT /catalog/aliases` | Publish a reader code → station mapping effective from a timestamp. Equal code and start replace that mapping. |
| `PUT /catalog/runs` | Publish or correct a run by ID. Run records carry a vehicle, route, carrier, inclusive time range and ordered unique stops. |
| `POST /taps` | Record one raw tap. New evidence returns 201, identical replay 200, and a competing payload with the same ID 409. |
| `GET /taps/{id}` | Read a raw tap together with current assignment or its issue. |
| `GET /journeys/{card}` | Reconstruct the card's journeys, list unresolved evidence, and show each journey's original receipt, cumulative refunds and refund balance with its vouchers. |
| `POST /refunds` | Record a connecting-journey refund voucher. New voucher returns 201, identical replay 200, same ID with another payload 409; cumulative refunds over the original receipt return 400. |
| `GET /refunds` | List refund vouchers in time/ID order; `?journey_id=` filters to one journey. |
| `GET /refunds/{id}` | Read one refund voucher. |
| `POST /journeys/{journeyID}/refunds` | Record a refund claimed against that original first swipe (the journey ID). A body `journey_id`, if present, must match the path. |
| `GET /journeys/{journeyID}/refunds` | List the refund vouchers claimed against one journey. |
| `GET /cycles` | Read the next monthly cycle, closed months and ledger revision. |
| `GET /cycles/{cycle}/preview` | Calculate the next open month's changes without saving them. |
| `POST /cycles/{cycle}/close` | Post that month and store its receipt. Repeating a completed close returns its original receipt. |
| `GET /cycles/{cycle}` | Retrieve the immutable closed receipt. |
| `GET /cycles/{cycle}/reconciliation` | Compare frozen line items with cycle totals and read opening and closing balances. |

Requests use JSON. `samples/month-end.json` contains the exact method, path and payload for each step. Timestamps use RFC 3339. Money uses integer cents. Resolution follows the reader alias effective at the tap instant. Run start determines the operating date, using UTC+08:00 and a 04:00 cutoff. Unknown runs and bad assignments remain visible for future correction. Run corrections replace the current published version and replay raw taps while closed receipts stay fixed.

A positive boarding opens a new journey. A zero-paid boarding joins the current journey within 90 minutes of its first boarding when the previous leg has ended at the same station. Alights must be later than the corresponding boarding and farther along its run. For simultaneous records, alights sort before boards, then IDs sort lexically within each kind. A missing alight gives the leg one provisional station interval of weight. Aggregated carrier weights divide the first payment, with remaining cents going to the largest fractional remainders and carrier ID breaking ties.

During a month preview, eligible events come from that or an earlier operating month. The service subtracts cumulative frozen postings from the current target for each journey and carrier. A later month can carry positive and negative changes for an old journey, including a reversal when corrected evidence invalidates the original posting. The sample initially posts January's 500 cents entirely to Alder. The late alight lets Birch's February leg join that journey. February posts Alder −167 and Birch +167, producing cumulative balances of Alder 333 and Birch 167. March has no repeated adjustment.

### Connecting-journey refunds

Refunds are durable evidence records (`POST /refunds`, or the journey-nested route). A voucher names the journey opened by the positive **original first swipe** — `journey_id` is that first tap's ID — and the first swipe's `paid_cents` is the receipt ceiling. Voucher `id` is the idempotency key exactly like a tap ID: an identical replay returns the stored voucher with 200 and stores nothing new; the same ID with a different payload returns 409. Partial refunds accumulate per journey, and a commit that would make the cumulative total exceed the original receipt is rejected with 400 (the error states the used, requested and remaining cents), so split refunds and replayed vouchers can never refund more than was received. A refund must reference a positive-paid board tap; an unknown journey is 404 and a reference to an alight or zero-paid transfer is 400. The canonical request fields are `id`, `journey_id`, `amount_cents`, `submitter` and `at` (`card` and `reason` are optional); when `at` is omitted the server stamps the commit time, and an identical retry that also omits `at` reuses the stored timestamp and still returns 200 with the same body. `carrier` is accepted as an alias for `submitter`, and responses echo it as `carrier`.

At every preview or close the journey target is `Divide` over its **currently qualified legs** with the amount set to the **net receipt** (`paid_cents` minus cumulative refunds). A refund that is processed together with a late supplementary tap (a 补刷 such as the delayed alight above) is therefore re-allocated on the same net base and the new leg weights in one recomputation. The voucher's `submitter` is audit metadata only: it may be a carrier with no leg on the journey (for example a refund desk or another carrier such as Cedar), and it never selects or receives a deduction; every carrier gets its recomputed net share through the ordinary target-minus-frozen delta. Refunds recorded before a cycle closes are included in that receipt; a refund recorded after closure never rewrites the frozen receipt — it only produces positive or negative deltas in the next **open** cycle (a full refund drives the target to zero and reverses all cumulative carrier balances). `GET /journeys/{card}` keeps the original `paid_cents` and exposes `refunded_cents`, `net_paid_cents` and `refund_balance_cents` (the still-refundable remainder), plus the journey's voucher list, so the original receipt and refund position remain queryable at any time. `samples/refund.json` replays a January close, a pre-补刷 100-cent desk refund, the late Alder alight, February's net 400 split (Alder 267 / Birch 133, delta Alder −233 / Birch +133), a March Birch-submitted 150 refund (March delta Alder −100 / Birch −50), a rejected 300-cent over-cap voucher, a sealed March close and a 50-cent April refund (April delta Alder −34 / Birch −16). Run it with `python3 samples/replay.py http://127.0.0.1:8080 refund.json` against a fresh ledger; the script checks each step's `expect` status and fails on mismatch.

The on-disk file is owned by one server process. In that process requests read consistent snapshots and writes are serialized, then replace the ledger with a complete file. Keep the local files on the same filesystem and use the default loopback bind for the example. The built-in health endpoint and HTTP tests need no network beyond the optional replay against localhost.
