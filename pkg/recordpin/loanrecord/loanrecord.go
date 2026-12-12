// Package loanrecord builds the records of a loan's life: the terms the
// borrower accepted, the disbursement and each repayment.
//
// A loan's records form a chain. Each carries its position (seq) and the
// SHA-256 of the record before it (prev), so a missing or altered record
// breaks every hash after it. Each also carries a random nonce, so a record
// cannot be rebuilt from guessed values and matched against its pinned hash.
//
// Records hold no phone number, name, national ID or user ID. Provider
// payment references appear only as keyed digests. The encoded bytes are
// what gets stored and handed out; only their hash is pinned.
package loanrecord

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/recordpin"
)

// Record format versions. A version changes whenever a field is added,
// removed or reinterpreted. Each is also the tag its records are pinned under.
const (
	AcceptanceVersion   = "microvault-loan-acceptance-v1"
	DisbursementVersion = "microvault-loan-disbursement-v1"
	RepaymentVersion    = "microvault-loan-repayment-v1"
)

// minRefKeyBytes is the shortest payment-reference key accepted.
const minRefKeyBytes = 32

var (
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
	railPattern     = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// Link places a record in its loan's chain. The first record of a loan is
// the zero Link; every later one points at the record before it.
type Link struct {
	Seq  int
	Prev string
}

// After returns the Link for the record that follows s.
func After(s Sealed) Link {
	return Link{Seq: s.Seq + 1, Prev: s.Record.SHA256}
}

// Header opens every record. Field order is encoding order.
type Header struct {
	Version       string `json:"version"`
	LoanReference string `json:"loanReference"`
	Seq           int    `json:"seq"`
	Prev          string `json:"prev"`
	// Nonce makes the record unguessable from its other fields.
	Nonce string `json:"nonce"`
}

func newHeader(version, loanReference string, link Link) Header {
	return Header{
		Version:       version,
		LoanReference: loanReference,
		Seq:           link.Seq,
		Prev:          link.Prev,
		Nonce:         rand.Text(),
	}
}

func (h Header) validate(version string) error {
	switch {
	case h.Version != version:
		return invalid(version, "version %q", h.Version)
	case strings.TrimSpace(h.LoanReference) == "":
		return invalid(version, "no loan reference")
	case h.Seq < 0:
		return invalid(version, "negative seq")
	case h.Seq == 0 && h.Prev != "":
		return invalid(version, "the first record has no prev")
	case h.Seq > 0 && !recordpin.IsSHA256(h.Prev):
		return invalid(version, "prev is not a SHA-256")
	case len(h.Nonce) < 16:
		return invalid(version, "nonce missing or too short")
	}
	return nil
}

// Sealed is an encoded record: the bytes to store and the hash to pin.
type Sealed struct {
	Version string
	Seq     int
	Bytes   []byte
	Record  recordpin.Record
}

func seal(version string, seq int, v any) (Sealed, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return Sealed{}, recordErr(version).Code(pkgErrors.CodeEncodeFailed).Wrap(err)
	}
	return Sealed{Version: version, Seq: seq, Bytes: raw, Record: recordpin.NewRecord(raw, version)}, nil
}

// RefDigester turns a provider payment reference into a keyed digest, so a
// record can name a payment without exposing it. The loan reference is part
// of the input, so the same payment reference digests differently per loan.
type RefDigester struct {
	key []byte
}

// NewRefDigester takes a hex key of at least 32 bytes.
func NewRefDigester(hexKey string) (*RefDigester, error) {
	key, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil || len(key) < minRefKeyBytes {
		return nil, oops.In(pkgErrors.DomainRecordPinning).Code(pkgErrors.CodeInvalidConfig).
			Errorf("RECORD_PINNING_REF_KEY must be hex of at least %d bytes", minRefKeyBytes)
	}
	return &RefDigester{key: key}, nil
}

// Digest returns the hex HMAC-SHA256 of ref for loanReference, or "" for an
// empty ref.
func (d *RefDigester) Digest(loanReference, ref string) string {
	if ref == "" {
		return ""
	}
	mac := hmac.New(sha256.New, d.key)
	mac.Write([]byte(loanReference))
	mac.Write([]byte{0})
	mac.Write([]byte(ref))
	return hex.EncodeToString(mac.Sum(nil))
}

// Money is an amount the record states.
type Money struct {
	// Local is in minor units of Currency.
	Local    int64
	Currency string
	// USDCStroops is the USDC that moved, in stroops.
	USDCStroops int64
}

func (m Money) validate(version string, localOptional bool) error {
	switch {
	case localOptional && m.Local == 0 && m.Currency == "":
		if m.USDCStroops <= 0 {
			return invalid(version, "USDC amount must be positive")
		}
		return nil
	case m.Local <= 0:
		return invalid(version, "local amount must be positive")
	case !currencyPattern.MatchString(m.Currency):
		return invalid(version, "currency %q is not ISO 4217", m.Currency)
	case m.USDCStroops <= 0:
		return invalid(version, "USDC amount must be positive")
	}
	return nil
}

func validateRail(version, rail string) error {
	if !railPattern.MatchString(rail) {
		return invalid(version, "rail %q is not a lowercase provider name", rail)
	}
	return nil
}

func validateTxHash(version, field, hash string) error {
	if hash != "" && !recordpin.IsSHA256(hash) {
		return invalid(version, "%s is not a lowercase hex transaction hash", field)
	}
	return nil
}

func validateDigest(version, digest string) error {
	if digest != "" && !recordpin.IsSHA256(digest) {
		return invalid(version, "payment reference digest is not a SHA-256")
	}
	return nil
}

func validateTimestamp(version, field, value string) error {
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		return invalid(version, "%s is not RFC 3339", field)
	}
	return nil
}

func timestamp(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

func invalid(version, format string, args ...any) error {
	return recordErr(version).Code(pkgErrors.CodeInvalidRecord).Errorf(format, args...)
}

func recordErr(version string) oops.OopsErrorBuilder {
	return oops.In(pkgErrors.DomainRecordPinning).With("record_version", version)
}
