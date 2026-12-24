// Package secrets loads one process's application secrets, from the
// environment or from OpenBao KV, as SECRET_SOURCE says.
package secrets

import (
	"context"
	"os"
	"slices"
	"strings"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/openbao"
)

// Path is one KV entry, holding one provider's secrets.
type Path string

// The KV entries.
const (
	Platform       Path = "platform"
	AfricasTalking Path = "africastalking"
	MobileSasa     Path = "mobilesasa"
	Mpesa          Path = "mpesa"
	Airtel         Path = "airtel"
	YellowCard     Path = "yellowcard"
	Chipper        Path = "chipper"
	Fonbnk         Path = "fonbnk"
	MoneyGram      Path = "moneygram"
	Didit          Path = "didit"
	Elliptic       Path = "elliptic"
	Merkle         Path = "merkle"
	Dub            Path = "dub"
	Database       Path = "database"
	// DatabaseMigrate holds the schema owner's password, for migrations only.
	DatabaseMigrate Path = "database-migrate"
)

// fields are the variables each entry holds. A field's name is the
// environment variable it replaces.
var fields = map[Path][]string{
	Platform:       {"JWT_SECRET", "USSD_CALLBACK_TOKEN", "SMS_CALLBACK_TOKEN", "ATTESTATION_REF_KEY"},
	AfricasTalking: {"AT_API_KEY"},
	MobileSasa:     {"MOBILESASA_API_TOKEN", "MOBILESASA_WEBHOOK_SECRET"},
	Mpesa: {"MPESA_CONSUMER_KEY", "MPESA_CONSUMER_SECRET", "MPESA_PASSKEY", "MPESA_INITIATOR_PASSWORD",
		"MPESA_CALLBACK_SLUG", "MPESA_HAKIKISHA_PASSWORD", "MPESA_HAKIKISHA_SIGNING_KEY"},
	Airtel:          {"AIRTEL_CLIENT_SECRET", "AIRTEL_CALLBACK_HMAC_KEY", "AIRTEL_CALLBACK_SLUG"},
	YellowCard:      {"YELLOW_CARD_PUBLIC_KEY", "YELLOW_CARD_SECRET_KEY"},
	Chipper:         {"CHIPPER_API_KEY", "CHIPPER_WEBHOOK_SECRET"},
	Fonbnk:          {"FONBNK_CLIENT_SECRET", "FONBNK_WEBHOOK_SECRET"},
	MoneyGram:       {"MONEYGRAM_CLIENT_SECRET"},
	Didit:           {"DIDIT_API_KEY", "DIDIT_WEBHOOK_SECRET"},
	Elliptic:        {"ELLIPTIC_API_KEY", "ELLIPTIC_API_SECRET"},
	Merkle:          {"MERKLE_API_KEY", "MERKLE_WEBHOOK_SECRET"},
	Dub:             {"DUB_API_KEY"},
	Database:        {"DB_PASSWORD", "REDIS_PASSWORD"},
	DatabaseMigrate: {"DB_MIGRATE_PASSWORD"},
}

// Register adds an entry and the variables it holds. Call it from an init
// function, before Boot or Load; it panics on a path or variable already
// registered.
func Register(path Path, names ...string) {
	if _, ok := fields[path]; ok || path == "" || len(names) == 0 {
		panic("secrets: bad or duplicate path " + string(path))
	}
	for _, name := range names {
		if isSecret(name) {
			panic("secrets: " + name + " is already registered")
		}
	}
	fields[path] = slices.Clone(names)
}

// Fields returns the variables p holds.
func (p Path) Fields() []string { return slices.Clone(fields[p]) }

// Paths returns every KV entry, sorted.
func Paths() []Path {
	ps := make([]Path, 0, len(fields))
	for p := range fields {
		ps = append(ps, p)
	}
	slices.Sort(ps)
	return ps
}

// Use is what a process needs from an entry.
type Use int

const (
	// Required loads the entry and fails when it is missing.
	Required Use = iota + 1
	// IfPresent loads the entry when it exists.
	IfPresent
	// Exists only checks that the entry exists; its values are never read.
	Exists
)

// Request maps each entry a process reads to what it needs from it. Entries
// not listed are not touched.
type Request map[Path]Use

// MigrationRequest is the request of a process that runs migrations: the
// schema owner's password when DB_MIGRATE_USER is set, the app's otherwise.
func MigrationRequest() Request {
	if os.Getenv("DB_MIGRATE_USER") != "" {
		return Request{DatabaseMigrate: Required}
	}
	return Request{Database: Required}
}

// Secret sources, from SECRET_SOURCE.
const (
	SourceEnv     = "env"
	SourceOpenBao = "openbao"
)

// DefaultMount is where KV v2 is mounted unless OPENBAO_KV_MOUNT says otherwise.
const DefaultMount = "secret"

// KVReader reads KV v2 entries.
type KVReader interface {
	ReadKV(ctx context.Context, mount, path string) (openbao.Secret, bool, error)
	KVExists(ctx context.Context, mount, path string) (bool, error)
}

// Secrets are one process's application secrets.
type Secrets struct {
	fromEnv bool
	values  map[string]string
	present map[Path]bool
}

// FromEnv serves secrets straight from the environment.
func FromEnv() *Secrets { return &Secrets{fromEnv: true} }

// Getenv returns a variable: a secret from wherever secrets come from,
// anything else from the environment.
func (s *Secrets) Getenv(name string) string {
	if s.fromEnv || !isSecret(name) {
		return os.Getenv(name)
	}
	return s.values[name]
}

// FromOpenBao reports whether secrets were read from OpenBao.
func (s *Secrets) FromOpenBao() bool { return !s.fromEnv }

// Present reports whether an entry exists. From the environment, that is
// whether any of its variables is set.
func (s *Secrets) Present(p Path) bool {
	if !s.fromEnv {
		return s.present[p]
	}
	for _, name := range fields[p] {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

func secretsErr(op string) oops.OopsErrorBuilder {
	return oops.In(pkgErrors.DomainKeyService).Tags("secrets").With(pkgErrors.AttrOperation, op)
}

// Source returns SECRET_SOURCE, env when unset.
func Source() (string, error) {
	switch s := strings.ToLower(strings.TrimSpace(os.Getenv("SECRET_SOURCE"))); s {
	case "", SourceEnv:
		return SourceEnv, nil
	case SourceOpenBao:
		return s, nil
	default:
		return "", secretsErr("source").Code(pkgErrors.CodeInvalidConfig).With("source", s).
			Errorf("SECRET_SOURCE must be env or openbao")
	}
}

// Load reads the entries req asks for from KV at mount. No variable of any
// entry may also be set in the environment.
func Load(ctx context.Context, kv KVReader, mount string, req Request) (*Secrets, error) {
	if err := checkEnvironment(); err != nil {
		return nil, err
	}
	if kv == nil && len(req) > 0 {
		return nil, secretsErr("load").Code(pkgErrors.CodeInvalidConfig).Errorf("no OpenBao client to read secrets with")
	}
	s := &Secrets{values: map[string]string{}, present: map[Path]bool{}}
	for _, path := range sortedPaths(req) {
		known, ok := fields[path]
		if !ok {
			return nil, secretsErr("load").Code(pkgErrors.CodeInvalidConfig).With("kv_path", string(path)).
				Errorf("unknown secret path")
		}
		if req[path] == Exists {
			found, err := kv.KVExists(ctx, mount, string(path))
			if err != nil {
				return nil, err
			}
			s.present[path] = found
			continue
		}
		secret, found, err := kv.ReadKV(ctx, mount, string(path))
		if err != nil {
			return nil, err
		}
		if !found {
			if req[path] == IfPresent {
				continue
			}
			return nil, secretsErr("load").Code(pkgErrors.CodeMissingDependency).With("kv_path", string(path)).
				Errorf("secret path not found in OpenBao")
		}
		for name, v := range secret.Fields {
			if !slices.Contains(known, name) {
				return nil, secretsErr("load").Code(pkgErrors.CodeInvalidConfig).
					With("kv_path", string(path), "field", name).Errorf("secret path holds a field it should not")
			}
			s.values[name] = v
		}
		s.present[path] = true
	}
	return s, nil
}

func checkEnvironment() error {
	var set []string
	for _, p := range Paths() {
		for _, name := range fields[p] {
			if os.Getenv(name) != "" {
				set = append(set, name)
			}
		}
	}
	if len(set) > 0 {
		return secretsErr("check_environment").Code(pkgErrors.CodeInvalidConfig).With("variables", set).
			Errorf("SECRET_SOURCE=openbao: remove secrets from the environment: %s", strings.Join(set, ", "))
	}
	return nil
}

func isSecret(name string) bool {
	for _, names := range fields {
		if slices.Contains(names, name) {
			return true
		}
	}
	return false
}

func sortedPaths(req Request) []Path {
	ps := make([]Path, 0, len(req))
	for p := range req {
		ps = append(ps, p)
	}
	slices.Sort(ps)
	return ps
}
