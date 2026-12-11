// Package nirium records loan acceptances with Nirium Audit Trail.
//
// The platform signs "nirium-audit-v1:<record sha256>" with its own Stellar
// Ed25519 record key and sends only the hash, the tag and the signature to a
// Nirium node, which pins them to IPFS and returns a CID. The record itself
// never leaves the platform. Anyone holding the record can recompute its hash
// and check it at https://nirium.xyz/verify or with nirium-cli.
package nirium

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/samber/oops"
	"github.com/stellar/go-stellar-sdk/keypair"

	"github.com/Shamba-Records-Limited/microvault/pkg/attest"
	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// ProviderName is the name the provider is selected and recorded under.
const ProviderName = "nirium"

// TestnetNodeURL is Nirium's public testnet node.
const TestnetNodeURL = "https://nirium-agent.fly.dev"

// Tag labels every record anchored by this provider.
const Tag = attest.AcceptanceVersion

const (
	agentID        = "microvault"
	statementLabel = "nirium-audit-v1:"
	defaultTimeout = 10 * time.Second
	maxBodyBytes   = 64 << 10
)

var _ attest.Recorder = (*Recorder)(nil)

// Config configures the provider.
type Config struct {
	// BaseURL is the Nirium node. Empty uses TestnetNodeURL, which is only
	// allowed off mainnet.
	BaseURL string
	// SecretKey is the record key's Stellar secret seed (S...). Use a key that
	// does nothing else: never the treasury, admin, compliance or a borrower
	// key. It holds no funds and needs no account on chain.
	SecretKey string
	// Mainnet is true when the platform runs on the public network.
	Mainnet bool
	// AllowMainnet must be set to record on mainnet.
	AllowMainnet bool
	// HTTPClient is optional; its zero value uses a client with a 10 s timeout.
	HTTPClient *http.Client
}

// Recorder satisfies attest.Recorder through a Nirium node.
type Recorder struct {
	baseURL string
	kp      *keypair.Full
	client  *http.Client
}

// New validates the configuration and returns a Recorder.
func New(cfg Config) (*Recorder, error) {
	if cfg.Mainnet && !cfg.AllowMainnet {
		return nil, niriumErr("new").Code(pkgErrors.CodeInvalidConfig).
			Errorf("recording on mainnet needs ATTEST_ALLOW_MAINNET=true")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		if cfg.Mainnet {
			return nil, niriumErr("new").Code(pkgErrors.CodeInvalidConfig).
				Errorf("NIRIUM_AUDIT_URL is required on mainnet")
		}
		base = TestnetNodeURL
	}
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://127.0.0.1") && !strings.HasPrefix(base, "http://localhost") {
		return nil, niriumErr("new").Code(pkgErrors.CodeInvalidConfig).
			Errorf("NIRIUM_AUDIT_URL must use https")
	}
	kp, err := keypair.ParseFull(strings.TrimSpace(cfg.SecretKey))
	if err != nil {
		return nil, niriumErr("new").Code(pkgErrors.CodeInvalidConfig).
			Errorf("NIRIUM_RECORD_SECRET_KEY is not a Stellar secret seed")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	return &Recorder{baseURL: base, kp: kp, client: client}, nil
}

// Signer returns the record key's public address, for publishing next to the
// product so borrowers and lenders know which key to trust.
func (r *Recorder) Signer() string { return r.kp.Address() }

type agentBlock struct {
	ID        string `json:"id"`
	Key       string `json:"key"`
	Signature string `json:"signature"`
}

type logRequest struct {
	Hash  string     `json:"hash"`
	Tag   string     `json:"tag"`
	Agent agentBlock `json:"agent"`
}

type logResponse struct {
	CID        string `json:"cid"`
	AttestedBy string `json:"attestedBy"`
}

// RecordAcceptance signs the record's hash and anchors it. Only the hash, the
// tag and the signature are sent. It makes one attempt.
func (r *Recorder) RecordAcceptance(ctx context.Context, a attest.Acceptance) (*attest.Receipt, error) {
	const op = "record_acceptance"
	raw, err := a.Encode()
	if err != nil {
		return nil, niriumErr(op).Code(pkgErrors.CodeEncodeFailed).Wrap(err)
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])

	sig, err := r.kp.Sign([]byte(statementLabel + hash))
	if err != nil {
		return nil, niriumErr(op).Code(pkgErrors.CodeEncodeFailed).Wrapf(err, "sign record hash")
	}
	body, err := json.Marshal(logRequest{
		Hash: hash,
		Tag:  Tag,
		Agent: agentBlock{
			ID:        agentID,
			Key:       r.kp.Address(),
			Signature: base64.StdEncoding.EncodeToString(sig),
		},
	})
	if err != nil {
		return nil, niriumErr(op).Code(pkgErrors.CodeEncodeFailed).Wrap(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/api/audit/log", bytes.NewReader(body))
	if err != nil {
		return nil, niriumErr(op).Code(pkgErrors.CodeBuildFailed).Wrap(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, niriumErr(op).Code(pkgErrors.CodeTransportFailed).Wrap(err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, niriumErr(op).Code(pkgErrors.CodeTransportFailed).Wrap(err)
	}
	if err := classifyStatus(op, resp.StatusCode, respBody); err != nil {
		return nil, err
	}

	var out logResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, niriumErr(op).Code(pkgErrors.CodeDecodeFailed).Wrapf(err, "decode audit/log response")
	}
	if out.CID == "" {
		return nil, niriumErr(op).Code(pkgErrors.CodeIncompleteResponse).Errorf("audit/log returned no cid")
	}
	// The node must confirm our key, or the receipt doesn't say who signed.
	if out.AttestedBy != r.kp.Address() {
		return nil, niriumErr(op).Code(pkgErrors.CodeIncompleteResponse).
			With("attested_by", out.AttestedBy).
			Errorf("audit/log did not confirm the record key's signature")
	}
	return &attest.Receipt{
		Provider:     ProviderName,
		Record:       raw,
		RecordSHA256: hash,
		Signer:       r.kp.Address(),
		Reference:    out.CID,
	}, nil
}

func classifyStatus(op string, status int, body []byte) error {
	switch {
	case status == http.StatusOK || status == http.StatusCreated:
		return nil
	case status == http.StatusTooManyRequests:
		return niriumErr(op).Code(pkgErrors.CodeRateLimited).
			With(pkgErrors.AttrStatusCode, status).Errorf("nirium node rate limited the request")
	case status >= 400 && status < 500:
		return niriumErr(op).Code(pkgErrors.CodeTransactionRejected).
			With(pkgErrors.AttrStatusCode, status).With("body", truncate(body)).
			Errorf("nirium node rejected the record")
	default:
		return niriumErr(op).Code(pkgErrors.CodeHTTPError).
			With(pkgErrors.AttrStatusCode, status).Errorf("nirium node unavailable")
	}
}

func truncate(b []byte) string {
	const n = 300
	if len(b) > n {
		return string(b[:n])
	}
	return string(b)
}

func niriumErr(op string) oops.OopsErrorBuilder {
	return oops.In(pkgErrors.DomainAttestation).Tags(ProviderName).With(pkgErrors.AttrOperation, op)
}
