# Stablecoin payment pilot (fictional)

A bank payment moves from instruction to approval, provider delivery, journal posting and reconciliation, and survives a killed worker without paying twice. A separate risk policy scores synthetic stablecoin observations and pauses new submissions when redemptions fail. All names, balances, costs and thresholds are invented; nothing here connects to a real bank, provider or chain.

## Run

Needs Go 1.25 (Go 1.21+ fetches it), PostgreSQL 16 binaries, `bash` and `curl`. Set `PG_BIN` if `initdb` and `pg_ctl` are not on `PATH`. No running server is needed: tests and demo start throwaway clusters on a unix socket and remove them.

```
make setup     # download modules, check PostgreSQL
make test      # vet, then every suite under the race detector
make demo      # payment trace through a SIGKILL, then the pause and shortfall table
make replay    # risk, liquidity and cost cases beside their expected answers
KEEP=1 make demo   # same demo, then leaves the dashboard up until Ctrl-C
```

## Architecture

```
C7 / reviewers --session--> api ----tx----> PostgreSQL <--lease-- worker --same key--> mock provider
                             ^                |     ^                                      |
                             +---- signed events ---|--------------------------------------+
                                              |     +-- replay -apply (observations, pause)
                                              +--> dashboard (SELECT-only role)
```

| Path | Contents |
|---|---|
| `cmd/pilot` | One binary: `setup`, `session`, `api`, `worker`, `provider`, `replay`, `dashboard` |
| `internal/payments` | API, state machine, approvals, outbox, events, journal. The only writer of payment state |
| `internal/dispatch`, `internal/provider` | Leased worker; provider client and mock |
| `internal/risk` | Policy, cash roll, stress and cost arithmetic. Cannot send a payment |
| `internal/dashboard` | Server-rendered pages, no JavaScript |
| `db/migrations` | Schema, constraints, triggers, roles, reconciliation view, fictional identities |
| `fixtures` | `payment-cases.json` (reference), policy, raw observations, cash roll, frozen API examples |
| `reports/recommendation.md` | One-page pilot recommendation |

## API

Every `/v1` call except provider events needs `Authorization: Bearer <token>` from `pilot session -identity <id>`. `fixtures/api-examples.json` freezes accepted and refused bodies. Errors are `{"error":{"code","message"}}`.

| Call | Result |
|---|---|
| `POST /v1/payments` with `Idempotency-Key` | 201 new, 200 same fields again, 409 changed fields, 423 paused |
| `POST /v1/payments/{id}/approvals`, empty body | 200, or 403 for the creator, 409 for a second vote |
| `GET /v1/payments/{id}` | State, history, unresolved reasons, provider acceptance, cash posting and reconciliation as separate facts |
| `PUT /v1/pilot/pause` `{"paused","reason"}` | Operator only |
| `POST /v1/provider/events` `{"event_id","provider_key","type","currency","amount_minor"}` | HMAC-signed. Types: accepted, settled, returned, rejected |

States: `pending_approval → approved → submitting → accepted → settled → returned`, with `unknown`, `rejected` and `manual_review`.

## Decisions

- **Intent before call.** The worker commits `submitting` before it contacts the provider. A crash or timeout therefore always leads to a status query. Only an explicit "not found" puts the payment back in the queue, with the same key.
- **The database holds the rules.** Unique keys cover idempotency, votes, event ids and journal effects. A deferred trigger rejects any entry that is not one debit and one credit equal to the instruction. Journal, event, approval and history rows cannot be changed, even by the table owner.
- **The pause also holds approved payments that were not sent yet**, and resends. Retrying an existing key still returns the original.
- **Every risk input is critical.** Stale, missing or future-dated data gives `hold` and no score. A failed gate pauses even if that report is old. `hold` does not pause submissions by itself, because the reference policy names them as different actions. A pause never lifts itself.
- **Green** needs fresh, complete data, an open gate and a score of zero. The dashboard recomputes this on each view.
- **An early return** opens an exception and is applied when the settlement arrives.

### Deviations from the specification

- Go replaces the Python model and Streamlit dashboard, by the owner's language rule. `risk/` and `app/` became `internal/risk` and `internal/dashboard`; SQL sits beside the code that uses it instead of in `db/queries`.
- The reference file gives bands only. The raw thresholds, observations and cash flows in `fixtures/` were invented here and are tested to reproduce its bands, scores and cash.
- Only the third-party stablecoin scenario exists. Deposit tokens and fund subscriptions are not modelled.
- Token receipt is optional in the specification and is not implemented.

## Acceptance

| Task | Automated test (`TestP6_...`) | Status |
|---|---|---|
| P6-01 | `01_FrozenExamples`, `01_IdentityComesFromTheSession`, `01_CheckedArithmetic` | pass |
| P6-02 | `02_IdempotentCreate`, `02_ConcurrentDuplicateSubmissions`, `02_DistinctApprovals`, `02_ConcurrentApprovals` | pass |
| P6-03 | `03_KilledWorkerRecoversToOnePosting` (SIGKILL of the real process), `03_FixtureTrace`, `03_JournalRejectsUnbalancedAndModifiedRows` and 12 more | pass |
| P6-04 | `04_ReferenceScoresAndPauseRules`, `04_StaleMissingAndFutureDataWithholdTheScore`, `04_BandEdgesAndHalfScores`, `04_LiquidityGapsAndCashRoll` | pass |
| P6-05 | `05_ExceptionDrillDownShowsEscapedSources`, `05_StaleObservationIsNeverGreen`, `05_DashboardCannotWrite`, `05_ReplayPageMatchesTheReference` | pass |
| P6-06 | `06_DemoReproducesTraceShortfallAndCost` (runs `scripts/demo.sh`), `06_CostDifference`, `06_RecommendationUsesFixtureNumbers` | pass |

Last run: `make test` from a copy of the source tree without build output, WSL2 Ubuntu 22.04, Go 1.25.0, PostgreSQL 16.16, on a machine shared with other builds. P6-07 to P6-09 are extensions and were not built. The specification asks for no performance measurements, so there is no `bench` target.

## Limitations

- Test sessions stand in for real authentication. There is no TLS or rate limiting, so every server refuses to bind anything but loopback. The dashboard has no sign-in and relies on that.
- The mock provider keeps its state in memory.
- `manual_review` ends when the provider reports an outcome. There is no operator endpoint to close it, or other exceptions, by hand.
- Only full returns are supported. A return with another amount opens an exception.
- A provider call already in flight when the pilot is paused is not recalled.
- One currency (CAD) is enabled. The policy is a classroom exercise, not a solvency or investment determination.

## License

The original code, documentation and fictional payment examples are licensed under [Apache 2.0](LICENSE).
