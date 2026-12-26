# LedgerGate

[![CI](https://github.com/hosseinbanaei/ledger-gate-payments/actions/workflows/ci.yml/badge.svg)](https://github.com/hosseinbanaei/ledger-gate-payments/actions/workflows/ci.yml)

**Live demo: <https://ledger-gate.banaei.dev>** (backend simulated in your browser; public demo API key
`lg_test_public_demo`, or "Open a sandbox")

A demonstration payment infrastructure: a REST API with a payment simulator, a double-entry ledger
enforced by the database, signed webhooks, reconciliation and cryptocurrency payments on test chains.

**No real money.** The service refuses mainnet chains and holds no private keys.

![Overview with payment counts and account balances](docs/screenshots/overview.png)

![Payments list and new payment form](docs/screenshots/payments.png)

![Reconciliation run with one finding](docs/screenshots/reconciliation.png)

## Browser demo

The demo serves the real dashboard templates from a Go program compiled to WebAssembly
(`internal/demo`, `cmd/demo`). Database, worker, webhook delivery and chain are replaced by in-memory
stand-ins; nothing leaves the tab, and the data resets when it is closed or on "Reset demo data".
The REST API is not part of the demo.

```sh
./scripts/build-demo.sh   # writes dist-demo/; serve it with /dashboard/* falling back to index.html
```

## Quick start

Requires Docker with Compose.

```sh
make env     # writes .env with random secrets
make dev     # database, API, worker, local chain and webhook receiver
```

| URL                                    | What it is                                        |
|----------------------------------------|---------------------------------------------------|
| http://127.0.0.1:8080/dashboard/       | Dashboard. "Open a sandbox" needs no registration |
| http://127.0.0.1:8080/openapi.yaml     | API description                                   |
| http://127.0.0.1:8081/                 | Webhook receiver, with an outage switch           |

`make observe` adds Prometheus (9095), Grafana (3005, user `admin`, password in `.env`) and Jaeger
(16686). `make down` stops everything and keeps the data.

## API example

```sh
BASE=http://127.0.0.1:8080
curl -X POST $BASE/v1/merchants -d '{"name":"Acme","email":"dev@example.com"}'   # returns api_key

curl -X POST $BASE/v1/payments -H "Authorization: Bearer $LG_KEY" -H "Idempotency-Key: order-1" \
  -d '{"amount":4200,"currency":"USD"}'

curl -X POST $BASE/v1/payments/$ID/confirm -H "Authorization: Bearer $LG_KEY" \
  -H "Idempotency-Key: order-1-confirm" -d '{"payment_method":"tok_success"}'
```

Test methods:

| Method               | Result                                                      |
|----------------------|-------------------------------------------------------------|
| `tok_success`        | Succeeds                                                    |
| `tok_decline`        | Declined                                                    |
| `tok_fail`           | Processor error                                             |
| `tok_pending`        | Pending, then succeeds                                      |
| `tok_expire`         | Pending until the intent expires                            |
| `tok_settle_short`   | Succeeds; processor reports less (reconciliation finding)   |
| `tok_settle_missing` | Succeeds; processor reports nothing (reconciliation finding) |

## Ledger

| Event                          | Debit                | Credit                                              |
|--------------------------------|----------------------|-----------------------------------------------------|
| Payment captured               | `processor_clearing` | `merchant_payable`, `fee_revenue`, `unallocated_funds` (excess) |
| Refund                         | `merchant_payable`   | `processor_clearing`                                |
| Chain reorganisation           | exact mirror of the capture entry                              ||

- Accounts are separate per merchant, currency and rail, so simulated and testnet funds never mix.
- The database rejects unbalanced entries, and any update, delete or truncate of ledger rows.
  A database superuser can still disable triggers; run the service with a role that is not one.
- The fee (2.5% by default) is kept when a payment is refunded.

## Webhooks

Each request carries `LedgerGate-Signature: t=<unix>,v1=<hex>`, where `v1` is HMAC-SHA256 of
`t + "." + body`. During a secret rotation there is one `v1` per active secret. Verify against the raw
body, reject timestamps older than five minutes and deduplicate by event `id`.
[`internal/webhook/sign.go`](internal/webhook/sign.go) is a reference implementation.

Failed deliveries are retried with exponential backoff (5 s base, doubling, 8 attempts by default).
Events can be replayed and keep their `id`.

## Chain payments

| Rail        | Environment   | How to pay                                             |
|-------------|---------------|--------------------------------------------------------|
| `sim_chain` | `simulated`   | Test endpoint or dashboard button; no blockchain       |
| `anvil`     | `local_chain` | Same, sent as a real transaction on a private node     |
| `sepolia`   | `testnet`     | Your own testnet wallet                                |

A payment succeeds after `LG_CONFIRMATIONS` blocks. If its transaction later disappears, the ledger
entry is reversed. Once it is `max(4 × confirmations, 20)` blocks deep it is no longer checked.
On-chain refunds are not supported, and funds sent after an intent expired are not tracked.

### Sepolia (optional)

This sends real testnet transactions. Use a dedicated test wallet and never a key that controls funds.

```sh
cast wallet import lg-test --interactive        # key stays in an encrypted keystore
forge create src/LedgerGatePay.sol:LedgerGatePay --root contracts \
  --account lg-test --rpc-url "$SEPOLIA_RPC" --broadcast
```

Set `LG_SEPOLIA_RPC_URL` (an `http` or `https` endpoint) and `LG_SEPOLIA_CONTRACT`, create a payment with `"rail":"sepolia"`, then:

```sh
cast send "$CONTRACT" "pay(bytes32)" "$REFERENCE" --value "$AMOUNT_GWEI"gwei \
  --account lg-test --rpc-url "$SEPOLIA_RPC"
```

## Development

```sh
make test-db     # throwaway PostgreSQL on port 55432
make test        # unit and integration tests
make ci          # format, lint, tests, contract tests, vulnerability and security scans, image
make load        # k6; VUS, DURATION and BASE_URL are configurable
```

Run the server with a high `LG_RATE_LIMIT` for load tests.

### Measured load

10 virtual users for 30 s (create, confirm, read), all containers and k6 on one laptop
(Intel i7-2630QM, 16 GB RAM, SATA SSD), with tracing enabled:

| Requests | Rate   | Errors | Median | p95    | Max    |
|----------|--------|--------|--------|--------|--------|
| 4846     | 159 /s | 0      | 48 ms  | 142 ms | 483 ms |

These numbers describe that machine only. The CPU was thermally limited during the run.

## Deployment

`compose.yml` alone is the deployable base: database, API and worker.

1. Point the subdomain at the host and terminate TLS in a reverse proxy that forwards to
   `127.0.0.1:8080`.
2. Set `POSTGRES_PASSWORD` and `LG_SECRET_KEY` in `.env`. Set `LG_TRUST_PROXY=true`, otherwise all
   visitors share one rate limit.
3. `docker compose up -d --build`
4. Check `https://<subdomain>/readyz` reports `"worker":"up"`.

Only the browser demo is hosted. The service needs a long-running container host and PostgreSQL.

A `db` volume created by PostgreSQL 17 does not start on 19; dump it and restore into a new volume.

Never deploy `compose.dev.yml`: it allows insecure cookies and webhooks to private addresses.

Before exposing it publicly, consider:

- Anyone can register and point webhooks at any public URL. Limits bound the traffic, not the intent.
- Sandbox data accumulates, because ledger rows cannot be deleted. Recreate the database periodically.
- Back up the `db` volume and `LG_SECRET_KEY`; without the key, webhook secrets cannot be decrypted.

## Threat model

| Threat                               | Control                                                              |
|--------------------------------------|----------------------------------------------------------------------|
| Stolen database reveals API keys     | Only SHA-256 hashes of 256-bit random keys are stored                |
| Stolen database reveals webhook keys | AES-256-GCM with a key held outside the database                     |
| Double charge or refund on retry     | Idempotency keys, row locks and a unique ledger source reference     |
| Tampering with history               | Append-only ledger and audit log                                     |
| Cross-merchant access                | Every query is scoped to the authenticated merchant                  |
| SSRF through webhook URLs            | Public addresses only, checked at dial time; redirects not followed  |
| Forged or replayed webhooks          | Signed timestamp and event IDs                                       |
| Cross-site dashboard requests        | `SameSite=Strict` cookie, cross-origin check, restrictive CSP        |
| Brute force and flooding             | Rate limits per address and merchant, body and time limits           |
| Accidental mainnet use               | Chain ID allow-list checked at start-up                              |

Not covered: per-key permissions, multi-instance rate limiting and encryption of data at rest.

## Layout

```
cmd/ledgergate   entry point: api, worker, all, migrate, receiver, health
internal/        httpapi, merchant, payment, ledger, webhook, recon, chain, dashboard, demo, obs, store
contracts/       Solidity contract and its tests
api/             OpenAPI description
deploy/          Prometheus, alerts, Grafana
load/            k6 script
tests/           integration tests
```
