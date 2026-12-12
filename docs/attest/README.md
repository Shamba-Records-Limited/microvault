# Acceptance records

When a borrower accepts a loan on USSD, the terms they saw and their PIN
confirmation live only in our database. If a borrower, a lender or a reviewer
later asks "what did this person agree to?", there is nothing they can check on
their own. An acceptance record fixes that, without putting personal data
anywhere.

Off by default. With `ATTEST_PROVIDER` unset nothing is built, signed or sent.

## What a record holds

`pkg/attest.Acceptance`, format `microvault-loan-acceptance-v1`:

| Field | Meaning |
|---|---|
| `loanReference` | the loan's short reference (`pkg/loanref`) |
| `disclosureSha256` | SHA-256 of the disclosure text exactly as shown on the handset |
| `template` | `ussd.DisclosureTemplate`, so a wording change is visible |
| `language` | session language |
| `principalLocal`, `currency` | principal in minor units |
| `durationDays`, `maxRepaymentLocal`, `dueDate` | the figures the disclosure stated |
| `acceptedAt` | when the PIN confirmed the loan, as declared by the platform |

No phone number, name, national ID or user ID. The record is encoded with a
fixed field order, so the same values always give the same bytes and the same
SHA-256.

## How it is used

The credit module's `LoanServiceAdapter` already receives the accepted
disclosure on `ussd.LoanRequest`. Once the loan reference exists:

```go
if rec != nil { // recorders.New returned nil: records are off
    if a, ok := ussd.AcceptanceFor(req, loanRef); ok {
        go func() {
            ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
            defer cancel()
            receipt, err := rec.RecordAcceptance(ctx, a)
            if err != nil {
                slog.WarnContext(ctx, "acceptance record failed, loan unaffected", slog.Any("error", err))
                return
            }
            // store receipt.Record, receipt.RecordSHA256, receipt.Signer and
            // receipt.Reference next to the loan
        }()
    }
}
```

A record never gates the loan: it is built after the decision and a failure is
logged, not returned. Providers make one attempt; retrying is the caller's call.

Keep `receipt.Record` private, next to the loan. Hand it to the borrower or a
lender when they ask. Anyone holding it can recompute its SHA-256 and check it
against the anchored one.

## Provider: Nirium Audit Trail (`ATTEST_PROVIDER=nirium`)

The platform signs `nirium-audit-v1:<record sha256>` with its own Stellar
Ed25519 record key and sends only the hash, the tag and that signature to a
Nirium node, which pins them to IPFS and returns a CID. The record itself never
leaves the platform. A record can be checked at https://nirium.xyz/verify
(paste the CID, then choose the record file under "Compare with your file") or
with `npx nirium-cli verify <cid> --hash <sha256> --require-signature`.

| Variable | Default | Meaning |
|---|---|---|
| `ATTEST_PROVIDER` | empty (off) | `nirium` to turn records on |
| `NIRIUM_RECORD_SECRET_KEY` | none | the record key's Stellar secret seed |
| `NIRIUM_AUDIT_URL` | `https://nirium-agent.fly.dev` (testnet) | the node; required on mainnet |
| `ATTEST_ALLOW_MAINNET` | `false` | must be `true` to record on the public network |

**The record key** does one thing. Never reuse the treasury, admin, compliance
or any borrower key. It holds no funds and needs no account on chain. Publish
its public address next to the product so borrowers and lenders know which key
to trust. Rotating means a new key going forward; old records stay valid under
the key that signed them.

Nirium is free during its beta, with notice before any pricing applies.

## What a record proves, and what it doesn't

- **Proves:** the holder of the record key declared, no later than the anchor,
  that this loan reference was accepted with this exact disclosure text and
  these figures; and the record has not changed since.
- **Doesn't prove:** who was holding the phone, that the borrower understood
  the terms, or that every acceptance produced a record. `acceptedAt` is the
  platform's own clock. Disbursements and repayments are proven by their own
  transactions, not by this record.
