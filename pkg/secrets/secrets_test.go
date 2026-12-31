package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/openbao"
)

type fakeKV struct {
	entries map[string]map[string]string
	err     error
	reads   []string
}

func (f *fakeKV) ReadKV(_ context.Context, mount, path string) (openbao.Secret, bool, error) {
	f.reads = append(f.reads, mount+"/"+path)
	if f.err != nil {
		return openbao.Secret{}, false, f.err
	}
	fields, ok := f.entries[path]
	if !ok {
		return openbao.Secret{}, false, nil
	}
	return openbao.Secret{Path: path, Version: 1, Fields: fields}, true, nil
}

func (f *fakeKV) KVExists(_ context.Context, mount, path string) (bool, error) {
	f.reads = append(f.reads, "meta:"+mount+"/"+path)
	if f.err != nil {
		return false, f.err
	}
	_, ok := f.entries[path]
	return ok, nil
}

func clearSecretEnv(t *testing.T) {
	t.Helper()
	for _, p := range Paths() {
		for _, name := range p.Fields() {
			t.Setenv(name, "")
		}
	}
}

func TestLoadServesRequestedEntries(t *testing.T) {
	clearSecretEnv(t)
	t.Setenv("CHIPPER_BASE_URL", "https://chipper.example")
	kv := &fakeKV{entries: map[string]map[string]string{
		"chipper":  {"CHIPPER_API_KEY": "ck", "CHIPPER_WEBHOOK_SECRET": "cw"},
		"platform": {"JWT_SECRET": "jwt"},
		"fonbnk":   {"FONBNK_CLIENT_SECRET": "not requested"},
	}}
	s, err := Load(context.Background(), kv, "secret", Request{Chipper: Required, Platform: Required, Airtel: IfPresent, Fonbnk: Exists, Dub: Exists})
	require.NoError(t, err)
	lookup := s.Getenv

	assert.Equal(t, "ck", lookup("CHIPPER_API_KEY"))
	assert.Equal(t, "cw", lookup("CHIPPER_WEBHOOK_SECRET"))
	assert.Equal(t, "jwt", lookup("JWT_SECRET"))
	assert.Empty(t, lookup("USSD_CALLBACK_TOKEN"), "a field the entry lacks is empty")
	assert.Empty(t, lookup("FONBNK_CLIENT_SECRET"), "an entry checked for existence is never read")
	assert.Empty(t, lookup("MERKLE_API_KEY"), "an entry not requested is never read")
	assert.Equal(t, "https://chipper.example", lookup("CHIPPER_BASE_URL"), "non-secrets come from the environment")
	assert.True(t, s.FromOpenBao())
	assert.True(t, s.Present(Chipper))
	assert.True(t, s.Present(Fonbnk))
	assert.False(t, s.Present(Dub))
	assert.False(t, s.Present(Airtel))
	assert.False(t, s.Present(Merkle))
	assert.ElementsMatch(t, []string{"secret/airtel", "secret/chipper", "secret/platform", "meta:secret/fonbnk", "meta:secret/dub"}, kv.reads)
}

func TestLoadRefusesSecretsLeftInEnvironment(t *testing.T) {
	clearSecretEnv(t)
	t.Setenv("DUB_API_KEY", "left behind")
	_, err := Load(context.Background(), &fakeKV{}, "secret", Request{Chipper: IfPresent})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DUB_API_KEY")
	assert.NotContains(t, err.Error(), "left behind")
}

func TestLoadRequiredEntryMissing(t *testing.T) {
	clearSecretEnv(t)
	_, err := Load(context.Background(), &fakeKV{}, "secret", Request{Platform: Required})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestLoadRefusesUnknownField(t *testing.T) {
	clearSecretEnv(t)
	kv := &fakeKV{entries: map[string]map[string]string{
		"chipper": {"CHIPPER_API_KEY": "ck", "CHIPPER_BASE_URL": "https://evil.example"},
	}}
	_, err := Load(context.Background(), kv, "secret", Request{Chipper: Required})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "should not")
}

func TestLoadRefusesUnknownPath(t *testing.T) {
	clearSecretEnv(t)
	_, err := Load(context.Background(), &fakeKV{}, "secret", Request{"nope": Required})
	require.Error(t, err)
}

func TestLoadWithoutReader(t *testing.T) {
	clearSecretEnv(t)
	_, err := Load(context.Background(), nil, "secret", Request{Platform: Required})
	require.Error(t, err)
	_, err = Load(context.Background(), nil, "secret", nil)
	require.NoError(t, err)
}

func TestLoadPassesReadErrors(t *testing.T) {
	clearSecretEnv(t)
	boom := errors.New("unreachable")
	_, err := Load(context.Background(), &fakeKV{err: boom}, "secret", Request{Platform: IfPresent})
	require.ErrorIs(t, err, boom)
}

func TestFieldsAreDistinct(t *testing.T) {
	seen := map[string]Path{}
	for _, p := range Paths() {
		for _, name := range p.Fields() {
			if other, ok := seen[name]; ok {
				t.Errorf("%s is in both %s and %s", name, other, p)
			}
			seen[name] = p
		}
	}
}

// Every field of every entry the core config reads must reach the config
// through the lookup, never straight from the environment.
func TestConfigReadsEveryFieldThroughLookup(t *testing.T) {
	clearSecretEnv(t)
	setConfigEnv(t)
	values := map[string]string{}
	for _, p := range Paths() {
		for _, name := range p.Fields() {
			values[name] = "value-of-" + name + strings.Repeat("-", config.MinGeneratedSecretLen)
		}
	}
	cfg, err := config.NewWith(func(name string) string {
		if v, ok := values[name]; ok {
			return v
		}
		return ""
	})
	require.NoError(t, err)

	found := map[string]bool{}
	collectStrings(reflect.ValueOf(cfg), found)
	for name, v := range values {
		assert.True(t, found[v], "%s never reached the config", name)
	}
}

func collectStrings(v reflect.Value, into map[string]bool) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			collectStrings(v.Elem(), into)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			collectStrings(v.Field(i), into)
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			collectStrings(v.Index(i), into)
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			collectStrings(v.MapIndex(k), into)
		}
	case reflect.String:
		into[v.String()] = true
	}
}

func setConfigEnv(t *testing.T) {
	t.Helper()
	env := map[string]string{
		"SERVER_ENVIRONMENT": "development", "SERVER_HOST": "localhost",
		"CORE_SERVER_PORT": "8080", "CREDIT_SERVER_PORT": "8081",
		"DB_HOST": "localhost", "DB_USER": "u", "DB_PASSWORD": "p", "DB_NAME": "n", "DB_PORT": "5432",
		"REDIS_HOST": "localhost", "REDIS_PORT": "6379", "STELLAR_RPC_URL": "https://rpc.example",
		"YELLOW_CARD_BUSINESS_ID": "b", "YELLOW_CARD_BUSINESS_NAME": "b", "FONBNK_CLIENT_ID": "f",
		"TREASURY_SECRET_KEY":     "SAN5L2CY3B57KZHWQ27KSO4DBRN7OLF4WON4REWDZYKR7A37OR4FQSTH",
		"SERVER_SECRET_KEY":       "SDDQRIBKZB4WZ2D6WA4US22YSHEUNMQQYMDYSTOHXCZXYZIK7XCHAW7S",
		"ADMIN_PUBLIC_KEY":        "GCP5U3Q3R5UH52BAPYK5E5ELRTW75KI5S66LFUBSU65IKXHSYTKGGC7Z",
		"USDC_ISSUER":             "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN",
		"CONTRACT_ID":             "CAAQEAYEAUDAOCAJBIFQYDIOB4IBCEQTCQKRMFYYDENBWHA5DYPSBFLM",
		"USSD_DIAL_STRING":        "*384*52203#",
		"AT_SANDBOX_MODE":         "true",
		"ENABLE_MULTI_SIG":        "true",
		"MULTI_SIG_LOW_THRESHOLD": "1", "MULTI_SIG_MEDIUM_THRESHOLD": "1", "MULTI_SIG_HIGH_THRESHOLD": "1",
		"KEY_SOURCE": "env",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func TestLoadWithoutRequestNeedsNoOpenBao(t *testing.T) {
	clearSecretEnv(t)
	s, err := Load(context.Background(), nil, DefaultMount, nil)
	require.NoError(t, err)
	assert.Empty(t, s.Getenv("JWT_SECRET"))
	assert.True(t, s.FromOpenBao())

	t.Setenv("JWT_SECRET", "left behind")
	_, err = Load(context.Background(), nil, DefaultMount, nil)
	require.Error(t, err, "the environment check still applies")
}

func TestDatabaseSecretsAreGuarded(t *testing.T) {
	for _, name := range []string{"DB_PASSWORD", "REDIS_PASSWORD", "DB_MIGRATE_PASSWORD", "ATTESTATION_REF_KEY"} {
		t.Run(name, func(t *testing.T) {
			clearSecretEnv(t)
			t.Setenv(name, "left behind")
			_, err := Load(context.Background(), nil, DefaultMount, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), name)
		})
	}
}

func TestFromEnv(t *testing.T) {
	clearSecretEnv(t)
	t.Setenv("CHIPPER_API_KEY", "ck")
	s := FromEnv()
	assert.Equal(t, "ck", s.Getenv("CHIPPER_API_KEY"))
	assert.True(t, s.Present(Chipper))
	assert.False(t, s.Present(Fonbnk))
	assert.False(t, s.FromOpenBao())
}

func TestSource(t *testing.T) {
	for in, want := range map[string]string{"": SourceEnv, "env": SourceEnv, " OpenBao ": SourceOpenBao} {
		t.Setenv("SECRET_SOURCE", in)
		got, err := Source()
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	t.Setenv("SECRET_SOURCE", "vault")
	_, err := Source()
	require.Error(t, err)
}

// The OpenBao image lists each path's fields in deploy/openbao/secrets.d for
// put-secrets.sh; the two must match.
func TestSecretsDirMatchesRegistry(t *testing.T) {
	dir := "../../deploy/openbao/secrets.d"
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	got := map[Path][]string{}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		require.NoError(t, err)
		got[Path(e.Name())] = strings.Fields(string(raw))
	}
	want := map[Path][]string{}
	for _, p := range Paths() {
		want[p] = p.Fields()
	}
	assert.Equal(t, want, got)
}

func TestRegister(t *testing.T) {
	t.Cleanup(func() { delete(fields, "extra") })
	Register("extra", "EXTRA_API_KEY")
	assert.Equal(t, []string{"EXTRA_API_KEY"}, Path("extra").Fields())
	assert.Panics(t, func() { Register("extra", "OTHER") }, "duplicate path")
	assert.Panics(t, func() { Register("again", "JWT_SECRET") }, "duplicate variable")
	assert.Panics(t, func() { Register("empty") }, "no variables")
}
