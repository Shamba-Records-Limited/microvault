// Package keyring loads the platform's Stellar keys for one process, from the
// environment or from OpenBao, as config.KeysConfig says.
package keyring

import (
	"context"
	"slices"

	"github.com/samber/oops"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/openbao"
)

// Name is a key's role, and its Transit key name in OpenBao.
type Name string

// The platform's keys.
const (
	Treasury       Name = "treasury"
	Server         Name = "server"
	Compliance     Name = "compliance"
	Nirium         Name = "nirium"
	MoneyGramAuth  Name = "moneygram-auth"
	MoneyGramFunds Name = "moneygram-funds"
)

// Use is what a process may do with a key.
type Use int

const (
	// Sign loads the key for signing; loading fails if it is missing.
	Sign Use = iota + 1
	// Read loads only the key's address; signing with it always fails.
	Read
	// SignIfPresent is Sign for a key the process can run without.
	SignIfPresent
)

// Request maps each key a process needs to what it may do with it. Keys not
// listed are not loaded.
type Request map[Name]Use

// Keyring holds the keys one process loaded.
type Keyring struct {
	signers map[Name]keys.Signer
}

func keyringErr(op string) oops.OopsErrorBuilder {
	return oops.In(pkgErrors.DomainKeyService).Tags("keyring").With(pkgErrors.AttrOperation, op)
}

// Get returns the named key, or nil if it was not requested or, for
// SignIfPresent, is not configured.
func (k *Keyring) Get(name Name) keys.Signer {
	if k == nil {
		return nil
	}
	return k.signers[name]
}

// Has reports whether the named key was loaded.
func (k *Keyring) Has(name Name) bool { return k.Get(name) != nil }

// Address returns the named key's address, or "" if it was not loaded.
func (k *Keyring) Address(name Name) string {
	if s := k.Get(name); s != nil {
		return s.Address()
	}
	return ""
}

// Option changes how Load works.
type Option func(*options)

type options struct {
	client *openbao.Client
}

// WithClient makes Load use an OpenBao client already logged in for this
// process. A nil client is ignored.
func WithClient(c *openbao.Client) Option {
	return func(o *options) { o.client = c }
}

// Load builds the keys req asks for from cfg.Keys and checks that keys which
// must differ do.
func Load(ctx context.Context, cfg *config.Config, req Request, opts ...Option) (*Keyring, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	var (
		kr  *Keyring
		err error
	)
	switch cfg.Keys.Source {
	case config.KeySourceOpenBao:
		kr, err = loadOpenBao(ctx, cfg.Keys.OpenBao, o.client, req)
	case config.KeySourceEnv, "":
		kr, err = loadEnv(cfg, req)
	default:
		return nil, keyringErr("load").Code(pkgErrors.CodeInvalidConfig).
			With("source", cfg.Keys.Source).Errorf("unknown key source")
	}
	if err != nil {
		return nil, err
	}
	if err := kr.checkDistinct(cfg); err != nil {
		return nil, err
	}
	return kr, nil
}

// FromSigners builds a keyring from signers already made, for tests.
func FromSigners(signers map[Name]keys.Signer) *Keyring {
	m := make(map[Name]keys.Signer, len(signers))
	for n, s := range signers {
		if s != nil {
			m[n] = s
		}
	}
	return &Keyring{signers: m}
}

func envSeed(cfg *config.Config, name Name) string {
	switch name {
	case Treasury:
		return cfg.Stellar.TreasurySecretKey
	case Server:
		return cfg.Stellar.ServerSecretKey
	case Compliance:
		return cfg.Compliance.ComplianceRoleSecretKey
	case Nirium:
		return cfg.Attestation.NiriumRecordSecretKey
	case MoneyGramAuth:
		return cfg.Payments.MoneyGram.AuthSecret
	case MoneyGramFunds:
		return cfg.Payments.MoneyGram.FundsSecret
	}
	return ""
}

func loadEnv(cfg *config.Config, req Request) (*Keyring, error) {
	kr := &Keyring{signers: make(map[Name]keys.Signer, len(req))}
	for _, name := range sortedNames(req) {
		use := req[name]
		seed := envSeed(cfg, name)
		if seed == "" {
			if use == SignIfPresent {
				continue
			}
			return nil, keyringErr("load_env").Code(pkgErrors.CodeMissingDependency).
				With(pkgErrors.AttrKeyName, string(name)).Errorf("no secret seed configured for key")
		}
		s, err := keys.NewLocalSigner(seed, cfg.Stellar.NetworkPassphrase)
		if err != nil {
			return nil, oops.With(pkgErrors.AttrKeyName, string(name)).Wrap(err)
		}
		if use == Read {
			kr.signers[name] = keys.AddressOnly(s.Address())
		} else {
			kr.signers[name] = s
		}
	}
	return kr, nil
}

func loadOpenBao(ctx context.Context, cfg config.OpenBaoConfig, client *openbao.Client, req Request) (*Keyring, error) {
	if client == nil {
		var err error
		client, err = openbao.New(openbao.Config{
			Address:      cfg.Address,
			RoleID:       cfg.RoleID,
			SecretID:     cfg.SecretID,
			SecretIDFile: cfg.SecretIDFile,
			CACertFile:   cfg.CACertFile,
			Mount:        cfg.Mount,
		})
		if err != nil {
			return nil, err
		}
	}
	kr := &Keyring{signers: make(map[Name]keys.Signer, len(req))}
	for _, name := range sortedNames(req) {
		use := req[name]
		key, found, err := client.LatestKey(ctx, string(name))
		if err != nil {
			return nil, err
		}
		if !found {
			if use == SignIfPresent {
				continue
			}
			return nil, keyringErr("load_openbao").Code(pkgErrors.CodeMissingDependency).
				With(pkgErrors.AttrKeyName, string(name)).Errorf("key not found in OpenBao")
		}
		if use == Read {
			kr.signers[name] = keys.AddressOnly(key.Address)
		} else {
			kr.signers[name] = openbao.NewSigner(client, key)
		}
	}
	return kr, nil
}

// checkDistinct rejects a server or compliance key equal to the treasury, any
// of the three equal to the admin key, and a reserve address equal to the
// treasury.
func (k *Keyring) checkDistinct(cfg *config.Config) error {
	errb := keyringErr("check_distinct").Code(pkgErrors.CodeInvalidConfig)
	if a := k.Address(Server); a != "" && a == k.Address(Treasury) {
		return errb.Errorf("server and treasury keys must have different addresses")
	}
	if a := k.Address(Compliance); a != "" && a == k.Address(Treasury) {
		return errb.Errorf("compliance and treasury keys must have different addresses")
	}
	for _, n := range []Name{Server, Compliance, Treasury} {
		if a := k.Address(n); a != "" && a == cfg.Stellar.AdminPublicKey {
			return errb.With(pkgErrors.AttrKeyName, string(n)).Errorf("key must not be the admin key")
		}
	}
	if t := k.Address(Treasury); t != "" && cfg.Stellar.ReserveAddress == t {
		return errb.Errorf("RESERVE_ADDRESS must differ from the treasury account")
	}
	return nil
}

func sortedNames(req Request) []Name {
	names := make([]Name, 0, len(req))
	for n := range req {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}
