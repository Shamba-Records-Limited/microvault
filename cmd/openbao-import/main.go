// Command openbao-import moves an existing Stellar seed into OpenBao Transit
// as a non-exportable Ed25519 key, then checks that OpenBao holds it under the
// seed's address. It reads the seed from a pipe, never from the command line:
//
//	read -rs SEED && printf %s "$SEED" | openbao-import -name treasury; unset SEED
//
// It logs in with the operator AppRole from OPENBAO_ADDR, OPENBAO_ROLE_ID,
// OPENBAO_SECRET_ID and OPENBAO_CA_CERT. A key already imported from the same
// seed is only checked again; a different key under the name is never replaced.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/strkey"

	"github.com/Shamba-Records-Limited/microvault/pkg/keys/openbao"
)

var names = []string{"treasury", "server", "compliance", "nirium", "moneygram-auth", "moneygram-funds"}

func main() {
	name := flag.String("name", "", "Transit key name: treasury, server, compliance, nirium, moneygram-auth or moneygram-funds")
	flag.Parse()
	if err := run(*name, os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, "openbao-import:", err)
		os.Exit(1)
	}
}

func run(name string, stdin *os.File) error {
	if !slices.Contains(names, name) {
		return fmt.Errorf("unknown key name %q", name)
	}
	if info, err := stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		return errors.New("pipe the seed in; it is not read from a terminal")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 1024))
	if err != nil {
		return err
	}
	seed := strings.TrimSpace(string(raw))
	clear(raw)
	kp, err := keypair.ParseFull(seed)
	if err != nil {
		return errors.New("input is not a Stellar seed")
	}
	rawSeed, err := strkey.Decode(strkey.VersionByteSeed, seed)
	if err != nil {
		return errors.New("input is not a Stellar seed")
	}
	defer clear(rawSeed)

	client, err := openbao.New(openbao.Config{
		Address:    os.Getenv("OPENBAO_ADDR"),
		RoleID:     os.Getenv("OPENBAO_ROLE_ID"),
		SecretID:   os.Getenv("OPENBAO_SECRET_ID"),
		CACertFile: os.Getenv("OPENBAO_CA_CERT"),
		Mount:      os.Getenv("OPENBAO_TRANSIT_MOUNT"),
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	existing, found, err := client.LatestKey(ctx, name)
	switch {
	case err != nil:
		return err
	case found && existing.Address != kp.Address():
		return fmt.Errorf("%s already exists in OpenBao as %s, not this seed's %s; not replacing it", name, existing.Address, kp.Address())
	case !found:
		wrapping, err := client.WrappingKey(ctx)
		if err != nil {
			return err
		}
		ciphertext, err := wrapForImport(wrapping, rawSeed)
		if err != nil {
			return err
		}
		if err := client.ImportKey(ctx, name, ciphertext); err != nil {
			return err
		}
	}

	key, found, err := client.LatestKey(ctx, name)
	if err != nil {
		return err
	}
	if !found || key.Address != kp.Address() {
		return fmt.Errorf("imported %s but OpenBao reports address %q, want %s", name, key.Address, kp.Address())
	}
	fmt.Printf("%s imported as %s (version %d)\n", name, key.Address, key.Version)
	return nil
}

// wrapForImport encodes the seed as PKCS #8 and wraps it the way Transit's
// import expects: an ephemeral AES-256 key under RSA-OAEP-SHA256, followed by
// the key wrapped under that AES key with RFC 5649.
func wrapForImport(wrapping *rsa.PublicKey, rawSeed []byte) ([]byte, error) {
	priv := ed25519.NewKeyFromSeed(rawSeed)
	defer clear(priv)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	defer clear(der)

	aesKey := make([]byte, 32)
	if _, err := rand.Read(aesKey); err != nil {
		return nil, err
	}
	defer clear(aesKey)

	wrappedAES, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, wrapping, aesKey, nil)
	if err != nil {
		return nil, err
	}
	wrappedKey, err := wrapKWP(aesKey, der)
	if err != nil {
		return nil, err
	}
	return bytes.Join([][]byte{wrappedAES, wrappedKey}, nil), nil
}
