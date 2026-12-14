# Attestation

Developer reference for **attest**: a signed, tamper-evident audit trail of
each loan, with no personal data leaving the platform.

Code: [`pkg/attest`](../../pkg/attest).

Off by default. With `ATTESTATION_PROVIDER` unset nothing is built, signed
or sent.

---

## What leaves the platform: a hash, never a record

Every provider gets the same three things: a record's SHA-256, its tag and the
platform's signature over the hash. The record bytes stay with the platform,
next to the loan, and are handed to a borrower, a lender or a reviewer when
they ask. Anyone holding a record can hash it and check the result against the
attested hash; nobody can get from the hash back to the record.

This applies to every provider. A provider that needs more than the hash is a
change to this design, not an option of one provider.

## The records of a loan

[`pkg/attest/loanrecord`](../../pkg/attest/loanrecord) builds three
kinds, each with its own format version, which is also the tag it is attested
under:

| Record | Version | When |
|---|---|---|
| `Acceptance` | `microvault-loan-acceptance-v1` | the borrower confirmed the terms with their PIN |
| `Disbursement` | `microvault-loan-disbursement-v1` | the payout reached the borrower |
| `Repayment` | `microvault-loan-repayment-v1` | one per repayment applied to the loan |

Every record opens with the same header:

| Field | Meaning |
|---|---|
| `version` | the format version above |
| `loanReference` | the loan's short reference (`pkg/loanref`) |
| `seq` | position in the loan's chain, from 0 |
| `prev` | SHA-256 of the record before it; empty for the first |
| `nonce` | random, set when the record is built |

**The chain.** `seq` and `prev` link each record to the one before it, so a
missing or altered record breaks every hash after it. An acceptance is always
`seq` 0. A loan with no terms screen starts its chain at the disbursement.
Build the next link with `loanrecord.After(previous)`.

**The nonce.** Loan figures are predictable: round amounts, fixed terms, a
short reference. Without the nonce, someone who knows a loan could rebuild
candidate records and match one against the attested hash. The nonce is fixed
once the record is built, so the stored bytes always hash to the same value.

**Acceptance** adds the SHA-256 of the disclosure text exactly as shown on the
handset, its template and language, the principal, currency, duration, maximum
repayment, due date and the accept time.

**Disbursement and Repayment** add the rail (`yellowcard`, `mpesa`, ...), the
local amount in minor units, the currency, the USDC amount in stroops, a digest
of the provider's payment reference, the vault transaction hash and the time.
A repayment also says whether it closed the loan, and leaves the local amount
and currency empty when its rail does not report them.

**Payment references are digested.** `loanrecord.RefDigester` keys an
HMAC-SHA256 with `ATTESTATION_REF_KEY` over the loan reference and the
provider reference, so a record names a payment without exposing it and the
same reference digests differently on two loans. The payment record
constructors take the raw reference and never store it.

No record holds a phone number, name, national ID or user ID.

**Store the sealed bytes, never rebuild them.** `Seal()` validates a record
and returns its bytes and the `attest.Record` to attest. Keep those bytes as
they are. Rebuilding a record from the loan's current data gives a new nonce
and a different hash.

## The contract

```go
type Attester interface {
    Name() string
    Attest(ctx context.Context, r Record) (Attestation, error)
}

type Record struct {
    SHA256 string // lowercase hex of the record bytes
    Tag    string // the record's format version
}

type Attestation struct {
    Provider string
    CID      string // where the attestation receipt lives on IPFS
    Signer   string // public key that signed the hash
    AttestedAt time.Time
}
```

`attesters.New(cfg.Attestation, mainnet)` returns the configured provider, or
nil when attestation is off.

## Rules for a provider

- **Send only the hash, the tag and your signature.** Never the record bytes,
  and nothing personal in tags, metadata or headers.
- **`Name` is stable and lowercase** (`nirium`). It is the key attestations are stored
  and selected under; renaming it orphans every attestation already recorded.
- **Attesting the same record twice is safe.** A second `Attest` must succeed, not
  fail as a duplicate.
- **Check what came back.** Confirm the receipt names your signer, and fail
  when it does not.
- **One attempt.** Return an error on a rate limit or an outage; the caller
  owns retries and backoff.
- **Errors use `samber/oops`** in the `attestation` domain.

## Adding a provider

**1.** Create `pkg/attest/<provider>/` and implement `attest.Attester`:

```go
package myprovider

var _ attest.Attester = (*Attester)(nil)

func (p *Attester) Name() string { return "myprovider" }

func (p *Attester) Attest(ctx context.Context, r attest.Record) (attest.Attestation, error) {
    if err := r.Validate(); err != nil {
        return attest.Attestation{}, err
    }
    // sign r.SHA256, send it with r.Tag, verify the receipt
}
```

**2.** Test it against a fake HTTP server (`httptest`), never the live
service: a fresh attestation, a repeat attestation, a rejected request, a rate limit, a
malformed response, and a test that the request carries only the hash, the tag
and the signature. Put a hand-run test against the provider's sandbox behind a
build tag.

**3.** Add it to `attesters.New` and document it under "Providers".

The general rules for contributing (branches, commits, lint, the CLA) are in
[CONTRIBUTING.md](../../CONTRIBUTING.md).

## Providers

### Nirium Audit Trail (`ATTESTATION_PROVIDER=nirium`)

The platform signs `nirium-audit-v1:<record sha256>` with its own Stellar
Ed25519 record key and sends the hash, the tag and that signature to a Nirium
node's `POST /api/audit/log`. The node pins them to IPFS and returns a CID and
the key it verified. Nothing is written on chain. A record can be checked at
https://nirium.xyz/verify (paste the CID, then choose the record file under
"Compare with your file") or with
`npx nirium-cli verify <cid> --hash <sha256> --require-signature`.

Sandbox run, by hand:
`go test -tags nirium_sandbox -run Sandbox -v ./pkg/attest/nirium/`

Nirium is free during its beta, with notice before any pricing applies.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `ATTESTATION_PROVIDER` | empty (off) | `nirium` turns attestation on |
| `ATTESTATION_REF_KEY` | none | hex key, at least 32 bytes, that digests payment references |
| `ATTESTATION_ALLOW_MAINNET` | `false` | must be `true` to attest on the public network |
| `NIRIUM_RECORD_SECRET_KEY` | none | the record key's Stellar secret seed |
| `NIRIUM_AUDIT_URL` | `https://nirium-agent.fly.dev` (testnet) | the node; required on mainnet |

**The record key** does one thing. Never reuse the treasury, admin, compliance
or any borrower key, and never derive it from one. It holds no funds and needs
no account on chain. Publish its public address so borrowers and lenders know
which key to trust. Rotating means a new key going forward; old records stay
valid under the key that signed them.

**The reference key** never changes once records exist: a new key gives new
digests, and old ones can no longer be matched to their payments.

## What the trail proves, and what it doesn't

- **Proves:** the holder of the record key declared, no later than the attestation,
  that this record existed with these exact bytes; and, through the chain, that
  the records of a loan have not been reordered, dropped or changed since.
- **Doesn't prove:** who was holding the phone, that the borrower understood
  the terms, or that every event produced a record. Times are the platform's
  own clock. Money movement itself is proven by the vault transactions and the
  providers' own records, which the records point to.
