# Payment Relay

Developer reference for the **relay**: the switch that decides which payment
provider handles one transaction, based on which of them prices it best.

It sits above the ramps rather than inside either one. The
[off-ramp](../offramp/README.md) knows how to pay a borrower through YellowCard,
Fonbnk, Chipper or MoneyGram; the relay decides *which*.

Code: [`pkg/payment/relay`](../../pkg/payment/relay) for the mechanism,
[`pkg/payment/relay/sources`](../../pkg/payment/relay/sources) for the three
providers we ship.

---

## The switch

`ENABLE_PAYMENT_PROVIDER_RELAY_SWITCH`, unset or `false` by default.

| Setting | Behaviour |
|---|---|
| Off | Every mobile-money payout goes to YellowCard. The other providers are not even quoted. |
| On | Every registered source (YellowCard, Fonbnk, Chipper when configured) is quoted concurrently at the loan's amount and the best post-fee rate wins. |

**This is a kill switch, not a feature gate.** Turning it off is always safe to
do under load: it restores the previous dispatch exactly, and a test asserts the
non-default sources record zero calls when it is off. A non-boolean value is
rejected at boot rather than silently read as false. A typo in a Coolify
variable would otherwise disable routing invisibly.

---

## The sources

| Source | Registered when | Directions | Pinned when it wins |
|---|---|---|---|
| YellowCard | Always; it is the default | Both | No: it is what an unpinned loan uses |
| Fonbnk | Fonbnk credentials are set | Both | No: its orders need a user email and IP address that USSD does not collect |
| Chipper | `CHIPPER_API_KEY` is set | Off-ramp only (`DirectionalSource`) | Yes: the loan carries `chipper` to dispatch |

MoneyGram has no source. Cash pickup is chosen by the borrower, not by price.

---

## What "best" means

Every provider's quote is reduced to one comparable number:
`RateQuote.EffectiveRate`, the **fiat that changes hands per unit of crypto,
after every fee on both legs**.

| Direction | Optimise | Because |
|---|---|---|
| Off-ramp (selling USDC) | Maximise | More shillings for the same USDC |
| On-ramp (buying USDC) | Minimise | It is a cost, not a yield |

**Never compare providers on a headline rate.** Two concrete traps:

- Fonbnk's `exchangeRateAfterFees` is `amountBeforeFees / amountAfterFeesUsd`,
  a pre-fee local amount over a post-fee USD one. It moves *opposite* to the
  user's outcome: on one observed quote it rose from 124.91 to 126.43 while the
  borrower's payout fell from 2,498 to 2,468 KES. Ranking on it picks the worse
  provider.
- YellowCard publishes no priced quote at all, only a headline rate and a
  per-channel fee. Its effective rate is computed in the source.
- Chipper publishes no fees. `GET /v1/rates/USDC/{fiat}` is all-in (the FX
  spread is inside it) and is the rate payouts execute at, so the source
  subtracts the deposit and payout fees from `CHIPPER_FEE_SCHEDULE`:
  `(amount − deposit fee − payout fee) × rate / amount`. Chipper takes both
  fees from our Chipper balance rather than the payout, but they are still a
  cost of the route, so they count. The source refuses to start if a mapped
  payout method has no fee rule: an unpriced quote would win for free. The
  schedule is an estimate for routing only; the fee recorded on a loan comes
  from the payout itself.

### Why the amount is always carried

Fees are banded and often flat. A 30 KES fee is 1.2% of a 2,498 KES payout and
15% of a 200 KES one, so the cheapest provider at one size is not the cheapest
at another. `RateRequest` therefore always carries the real amount, and nothing
caches a rate per corridor.

---

## Scope: what the relay may and may not decide

**Mobile money only.** Cash pickup is a rail the borrower chose at the USSD
menu, not a price decision. A better rate must never move someone away from
collecting cash at an agent, so a cash-pickup loan is not even quoted.

**Never over an explicit pin.** If the caller attached provider `Options`, they
have already chosen; the relay does not second-guess it.

**A relay failure is not a loan failure.** If no provider can be quoted, the
loan is priced at the shared rate with no provider pinned, and the borrower is
disbursed through the default provider.

---

## How routing reaches dispatch

Routing happens **once, before anything is borrowed**, so the loan's USDC
principal is priced at the rate that will actually execute:

1. The USSD `submitLoan` step asks the rate service for a disbursement quote
   (`ussd.DisbursementQuoter`), mobile money only.
2. The credit rate service converts the requested amount at the shared rate,
   asks `Router.Best` for the winner at that amount, and:
   - on a **Chipper** win, prices the loan at Chipper's own sell rate with the
     entry buffer and returns `chipper` as the provider;
   - on a YellowCard or Fonbnk win, with routing off, or on any failure,
     returns the shared rate and no provider.
3. The provider rides `LoanRequest.RampProvider` onto the loan. Disbursement
   builds that provider's options (`chipper.Options` for Chipper), and the
   off-ramp registry resolves the adapter from them. It never re-routes.

Fonbnk can win a quote but is never pinned (see [the sources](#the-sources)).

Chipper's rate is the source of truth for a loan Chipper disburses; if Chipper
cannot be quoted, the loan is not pinned and falls back to YellowCard at the
shared rate. At disbursement the entry rate of a Chipper loan is requoted from
Chipper itself, not the FX orchestrator.

---

## The margin guard

`Best` routes. `BestWithinMargin` additionally quotes the **opposite** direction
and refuses when a round trip would sell crypto for less than it costs to buy
back, beyond `MinRoundTripMarginPct`, error code `margin_too_low`.

That doubles the quote calls, so it is a separate method rather than something
on the borrower hot path. It belongs on treasury-scale movements.

`Spread` exposes the same figures for monitoring without refusing anything. On
the observed sandbox corridor it reports **−6.97%**: buying USDC cost 132.65
KES, selling yielded 123.40.

---

## Adding a provider

The relay package imports no vendor. Implement `RateSource`, register it, and it
competes on equal terms:

```go
registry := relay.NewRegistry()
registry.MustRegister(sources.NewYellowCardSource(...))
registry.MustRegister(myBankSource{})

router, err := relay.New(relay.Config{
    Registry: registry,
    Enabled:  cfg.Payments.EnableProviderRelaySwitch,
    Default:  "yellowcard",
})
```

Three rules for a source:

- **Return an error, never a zero rate.** A zero wins an on-ramp by being
  smallest.
- **Use `relay.SourceErr`** so failures land in the same domain and attribute
  keys as the platform's own.
- **Implement the optional `DirectionalSource`** on a one-way rail. Chipper is
  wired for off-ramps only, so the Router skips it for on-ramps instead of
  logging a failure per transaction.

The platform's own sources live in the `sources` subpackage, which is the only
thing under `relay` that imports a provider client.

---

## Failure behaviour

| Situation | Result |
|---|---|
| One source errors | Logged, excluded, routing continues on the rest |
| Every source errors | `rate_unavailable`; the caller falls back to the default |
| A source panics | Recovered at the goroutine boundary, excluded like any failure. Surfaces as `panic_recovered` when it was the only source. |
| No source serves the direction | `corridor_unavailable`, not a misleading "all providers failed" |

Sources are quoted concurrently. A provider source is third-party-facing code
running on our goroutines, which is why the panic recovery is there rather than
trusted not to be needed.

---

## Related

- [Off-ramp overview](../offramp/README.md): the providers being routed between.
- [chipper.md](../offramp/chipper.md): the deposit-then-payout flow, fees
  and the float the Chipper source prices against.
- [fonbnk.md](../offramp/fonbnk.md): why a Fonbnk quote costs one call, and what
  its effective rate is derived from.
- [yellowcard.md](../offramp/yellowcard.md): the buy/sell rate semantics the
  YellowCard source depends on.

The general rules for contributing (branches, commits, lint, the CLA) are in [CONTRIBUTING.md](../../CONTRIBUTING.md).
