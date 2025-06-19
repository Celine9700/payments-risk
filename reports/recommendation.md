# Pilot recommendation

Fictional exercise. Every name, volume, cost, balance and threshold is invented. This is not a solvency, investment or legal determination.

**Decision owner:** Head of Institutional Payments (fictional role).

**Recommendation.** Run a limited synthetic pilot on the conventional integration. Do not commit to the managed tokenization service yet. Keep the bank's own journal authoritative, and keep the pilot paused whenever the redemption gate fails.

## Why

**Cost.** At 80,000 instructions a year for three years, the conventional integration costs CAD 771,000 and the managed service CAD 834,000. The managed service must show at least CAD 63,000 of additional, measured benefit to break even.

**Liquidity.** Usable cash does not cover every stress on a CAD 10,000.00 position. All 10% withdrawals are met.

| Withdrawal | Unmet at day 1 | Unmet at day 7 | Unmet at day 30 |
|---|---:|---:|---:|
| 25% (CAD 2,500.00) | CAD 700.00 | 0 | 0 |
| 40% (CAD 4,000.00) | CAD 2,200.00 | CAD 1,400.00 | 0 |

**Control.** In the recorded drill, the worker was killed after the provider accepted a CAD 125.00 payment. Recovery asked the provider before doing anything else and left one posting with two balanced lines, although the settlement event arrived twice.

## Operating rules for the pilot

- A failed redemption gate pauses new submissions, whatever the score. The reference case scores only 20 and still pauses.
- Stale or missing data withholds the score. It is shown as a hold, never as a clear result.
- Status checks, reconciliation and returns continue during a pause. Only an operator can resume.
- An unresolved exception has to be closed by its owner before the pilot is called complete.

## Evidence that would reverse this

| Evidence | New decision |
|---|---|
| Measured benefits of the managed service above CAD 63,000 over three years, with no time saving counted twice | Choose the managed service |
| A changed volume or price that makes the managed service cheaper when the cost table is rerun | Choose the managed service |
| A drill that produces a duplicate posting or an unexplained reconciliation break | Stop the pilot |
| A committed cash source that does not cover the CAD 2,200.00 day-1 gap, if 40% withdrawals must be met | Do not launch |

## What this does not show

The provider is a mock and the observations are synthetic. No bank, issuer or client took part. Tax, financing and discounting are excluded, as in the source case.
