# Kusoor

[![ci](https://github.com/AsamehELsayed/kusoor/actions/workflows/ci.yml/badge.svg)](https://github.com/AsamehELsayed/kusoor/actions/workflows/ci.yml)

Buy a fraction of a share with any amount of money, while the broker only ever sells whole shares.

Kusoor is a fractional-share batching engine written in Go on PostgreSQL. The interesting part is keeping every piastre and every share fraction accounted for when orders race each other and the broker misbehaves.

> **This is a simulation.** The broker is fake, the money is not real, and nothing here is investment advice.

![Investor screen: balance, new order form and the journey of a filled order](docs/images/investor.jpg)

*The demo page is in Arabic. An order for 200 EGP of COMI at 80.15 EGP a share, filled as 2.495321 shares.*

## How it works

1. An investor places a buy order for an amount, or a sell order for a quantity. The money or shares are reserved in the same transaction.
2. A worker groups the open orders of each ticker into a batch and nets buys against sells.
3. Only the net goes to the broker, rounded to whole shares.
4. The result is split between the orders at one price and posted as a single double-entry journal entry. What is left over goes to the house account.

The order above, as it lands in the ledger: the broker sold 3 whole shares for 240.45 EGP, the investor got 2.495321 of them for 200.00 EGP, and the house kept the other 0.504679, paying 40.45 EGP for it. Each asset sums to zero.

![Settlement entry: every asset sums to zero](docs/images/settlement-entry.jpg)

![Order journey from placement to settlement](docs/diagrams/en-order-journey.png)

## Money correctness

- Money is an integer number of piastres. There are no floating-point amounts.
- One share is 1,000,000 units. This is a design choice of the project.
- A buyer's quantity is rounded down. Cash is rounded half to even (banker's rounding).
- Shares are allocated with the largest-remainder method, so the parts add up to the whole.
- The price is kept as an exact ratio. Multiplications that could overflow `int64` use `math/big`, and totals are overflow-checked.
- Buyers are estimated with a 1% safety margin, so a slightly worse broker price does not over-buy.

## Five invariants

| # | Invariant | Enforced by |
|---|---|---|
| 1 | Every asset sums to zero in the journal | A check in the code and a database trigger on each insert statement |
| 2 | Journal rows are never updated or deleted; corrections are reversal entries | Triggers, and a database role without that right |
| 3 | User and house available balances never go below zero | A table constraint and conditional updates |
| 4 | An order or a broker execution is never applied twice | Unique idempotency keys |
| 5 | Our totals match the broker's after reconciliation | A reconciliation run that halts the asset on a confirmed difference |

![Money movement: one balanced entry or nothing](docs/diagrams/en-money-flow.png)

## When things go wrong

- **Lost reply.** The broker may have executed, so the money is not released. The same order is sent again with the same id, with exponential backoff.
- **Duplicate execution report.** It is stored once. The same id with different data is treated as an error.
- **Crash between deciding and sending.** The broker message is written to an outbox table in the same transaction as the batch.
- **Two workers at once.** Orders and messages are claimed with `FOR UPDATE SKIP LOCKED`, and state changes require the old state.
- **A real difference with the broker.** An order still in flight is not a difference. A confirmed one stops new batches for that asset until a person resolves it with a note.

## Architecture

![Runtime architecture](docs/diagrams/en-architecture.png)

| Path | What lives there |
|---|---|
| `internal/engine` | Pure money math: netting, pricing, rounding, allocation. No database. |
| `internal/ledger` | Double-entry journal, balances, reservations |
| `internal/app` | Orders, batches, outbox relay, reconciliation, API keys |
| `internal/broker` | Fake broker with rejects, partial fills, lost replies, duplicates, outages and hangs |
| `internal/httpapi`, `internal/worker` | HTTP API and the periodic worker |
| `internal/sim` | Whole-system simulator with its own invariant checker |
| `web/` | React demo page |
| `db/` | Migrations and queries (`sqlc`) |

## Run it

You need Go 1.27, Docker and Node 24.

### Demo page (Windows PowerShell)

```powershell
go install github.com/pressly/goose/v3/cmd/goose@v3.30.2
./scripts/demo.ps1
```

Open `http://127.0.0.1:8080` and paste the admin token the script prints. Each run recreates a database named `kusoor_demo`. Demo mode only listens on your own machine.

### API only (bash)

```bash
docker compose up -d --wait
export DATABASE_URL='postgres://kusoor:kusoor_dev@localhost:5432/kusoor?sslmode=disable'
go run github.com/pressly/goose/v3/cmd/goose@v3.30.2 -dir db/migrations postgres "$DATABASE_URL" up
export ADMIN_TOKEN=$(openssl rand -hex 24)
BATCH_INTERVAL=5s go run ./cmd/api
```

The fake broker keeps its state in memory. If you restart the server on a database that already has trades, reconciliation will halt assets, so start from an empty database (`docker compose down -v`, which deletes all local data of this project).

In a second terminal, with the same `ADMIN_TOKEN`:

```bash
BASE=http://127.0.0.1:8080
KEY=$(curl -s -X POST $BASE/v1/admin/users/1/keys -H "Authorization: Bearer $ADMIN_TOKEN" | sed -E 's/.*"key":"([^"]+)".*/\1/')

curl -s -X POST $BASE/v1/admin/deposits -H "Authorization: Bearer $ADMIN_TOKEN" -H "Idempotency-Key: d1" \
  -d '{"user_id":1,"amount_piastres":50000}'

curl -s -X POST $BASE/v1/orders -H "Authorization: Bearer $KEY" -H "Idempotency-Key: o1" \
  -d '{"side":"buy","ticker":"COMI","amount_piastres":20000}'

sleep 8
curl -s $BASE/v1/orders -H "Authorization: Bearer $KEY"
curl -s $BASE/v1/balances -H "Authorization: Bearer $KEY"
```

## API

| Route | Who | What |
|---|---|---|
| `POST /v1/orders` | user | Buy (`amount_piastres`) or sell (`qty_units`) |
| `GET /v1/orders` | user | Their last 50 orders |
| `GET /v1/orders/{id}` | user | One of their orders |
| `GET /v1/balances` | user | Available and reserved per asset |
| `POST /v1/admin/users/{id}/keys` | admin | Issue a key (shown once, stored hashed) |
| `DELETE /v1/admin/keys/{id}` | admin | Revoke a key |
| `POST /v1/admin/deposits` | admin | Record a confirmed deposit |
| `GET /v1/admin/halts` | admin | Halted assets |
| `POST /v1/admin/halts/{asset}/resolve` | admin | Lift a halt with a note |
| `GET /healthz` | anyone | Health check |

`POST /v1/orders` and `POST /v1/admin/deposits` need an `Idempotency-Key` header. Repeating a request returns the same result; reusing a key with different data returns 409. Demo mode adds two read-only routes, `GET /v1/demo/prices` and `GET /v1/admin/demo/batches`.

## Tests

```bash
go test -count=1 ./...        # needs DATABASE_URL and a migrated database
cd web && npm ci && npm test
```

Database tests are skipped when `DATABASE_URL` is not set. CI runs `go test -race`, a `sqlc` drift check and a full migration round trip (up, all the way down, up again).

Measured on one laptop with PostgreSQL 17 in Docker. Raw output is in [`docs/reports`](docs/reports).

| What | Result |
|---|---|
| Go test functions | 149 (166 with subtests), most against a real PostgreSQL |
| Front-end tests | 51 |
| Statement coverage | engine 91.0%, httpapi 91.8%, ledger 88.6%, worker 85.1%, app 76.4% |
| Concurrency | 1,000 orders race for a balance that covers 600: exactly 600 accepted |
| Simulation | 120 seeded runs, 36,625 orders, 10,200 invariant checks, 0 violations |
| Manual mutations | 10 deliberate bugs, 9 caught by tests (measured before the later performance changes and fixes) |

```bash
go run ./cmd/sim -wipe -scenarios all -seeds 20
```

`-wipe` erases the database the simulator runs against.

### Performance

| Orders | Batches | Preparing batches | Sending and settling |
|---|---|---|---|
| 100 | 3 | 0.18 s | 0.5 s |
| 1,000 | 3 | 0.7 s | 3.2 s |
| 10,000 | 3 | 8.4 s | 31.7 s |
| 20,000 | 6 | 17.5 s | 70.9 s |

Sending and settling 10,000 orders first took 891 s. The balance trigger re-read the whole entry for every inserted line, and balances were updated one line at a time. Checking once per insert statement and updating balances in a fixed number of statements brought it down to 31.7 s. A batch is capped at 5,000 orders to keep settlement within one worker round.

## Known limits

- The broker is fake and lives in memory, so the API and the worker run in one process.
- No TLS, no rate limiting and no admin token rotation. The server listens on localhost by default.
- The limited database role is entered with `SET ROLE` from the owner login. It guards against bugs in the code, not against SQL injection.
- The database blocks updates and deletes of journal rows, but a balanced pair of lines could still be appended to an old entry.
- Settling a large batch locks the broker account row, so deposits wait for it.
- If the broker records a deposit and the ledger write then fails, reconciliation reports a difference until the request is retried.
- An asset with a batch in flight is not confirmed, so a stuck message delays finding a real difference.

## Design notes

Decisions, milestone plans and walkthroughs are in [`docs/study`](docs/study) and [`docs/plans`](docs/plans). They are written in Arabic.

## License

[MIT](LICENSE)
