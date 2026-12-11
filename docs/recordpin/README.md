# Record Pinning

Developer reference for **recordpin**: the port that pins small, signed records
to IPFS through a pluggable provider, so anyone holding a record's hash can
fetch it and check it without asking us.

Code: [`pkg/recordpin`](../../pkg/recordpin).

Status: the interface only. No provider ships yet and nothing in the platform
calls it. When it is wired in, it sits behind a switch that is off by default.

---

## The contract

```go
type Pinner interface {
    Name() string
    Pin(ctx context.Context, r Record) (Pinned, error)
}

type Record struct {
    Bytes  []byte // canonical JSON, signature already inside
    SHA256 string // lowercase hex of Bytes
    Tag    string
}

type Pinned struct {
    Provider string
    CID      string
    Document []byte // the exact bytes the provider pinned
    URL      string
    PinnedAt time.Time
}
```

Build records with `recordpin.NewRecord(canonical, tag)`. It hashes the bytes
and keeps its own copy, so a caller reusing its buffer cannot change a record
after the fact.

## A record's identity is its hash, not its CID

A provider may pin the record as it is, or wrap it in a document of its own and
pin that. The same record can therefore carry a different CID on each
provider. Everything that refers to a record (a later record pointing at an
earlier one, a link handed to a reader) uses `Record.SHA256`. A CID only says
where one copy can be fetched.

## Rules for a provider

- **`Name` is stable and lowercase** (`nirium`, `filebase`, `kubo`). It is the
  key callers store each pin under and select providers by, so renaming it
  orphans every pin already recorded.
- **Pinning the same record twice is safe.** Callers retry on any error, so a
  second `Pin` of a record must succeed and return the same CID, never a
  duplicate or an error.
- **`Document` holds the exact bytes pinned**, byte for byte: the record
  itself, or the provider's wrapper around it. Re-pinning those bytes on any
  IPFS service reproduces the same CID, which is how pins survive a provider
  going away. Never return re-encoded or pretty-printed JSON.
- **Check what came back.** If the provider reports a content hash, compare it
  with `Record.SHA256` and fail on a mismatch. If it pins the bytes as they
  are, compute the CID locally and compare.
- **Send nothing beyond the record.** Records are built without personal data;
  a provider must not attach phone numbers, names or account identifiers in
  tags, metadata or headers.
- **Return an error on a rate limit**, never block until the window reopens.
  Callers own backoff.
- **Errors use `samber/oops`** with the provider's name as the domain, so
  failures land in the same log attributes as the rest of the platform.

## Adding a provider

**1.** Create `pkg/recordpin/<provider>/` and implement `recordpin.Pinner`:

```go
package myprovider

import (
    "context"

    "github.com/Shamba-Records-Limited/microvault/pkg/recordpin"
)

type Pinner struct { /* http client, base URL, credentials */ }

func New(/* options */) *Pinner { /* ... */ }

var _ recordpin.Pinner = (*Pinner)(nil)

func (p *Pinner) Name() string { return "myprovider" }

func (p *Pinner) Pin(ctx context.Context, r recordpin.Record) (recordpin.Pinned, error) {
    // upload r.Bytes (or the provider's wrapper), verify, return the exact bytes pinned
}
```

**2.** Test it against a fake HTTP server (`httptest`), never the live
service. Cover a fresh pin, a repeat pin of the same record, a hash or CID
mismatch, a rate-limit response and a malformed response. Keep a golden test
that fixes the expected CID or hash for one known record, so a change in
encoding is caught.

**3.** Document it here under "Providers": what it pins (the record or a
wrapper), its CID version, its limits and the options it needs.

The general rules for contributing (branches, commits, lint, the CLA) are in
[CONTRIBUTING.md](../../CONTRIBUTING.md).

## Providers

None yet. Nirium, a Stellar-ecosystem service that wraps each record in a
signed receipt document, is planned first; a provider that pins the record
bytes as they are (Filebase or a Kubo node) may follow.
