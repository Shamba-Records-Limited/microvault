package secrets

import (
	"context"
	"os"
	"strings"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/openbao"
)

// Booted is what a process starts with.
type Booted struct {
	Config  *config.Config
	Secrets *Secrets
	// OpenBao is the logged-in client for the keyring to reuse; nil with
	// SECRET_SOURCE=env or an empty request.
	OpenBao *openbao.Client
}

// Boot loads this process's configuration. With SECRET_SOURCE=openbao it logs
// in to OpenBao and reads the entries req asks for; an empty req needs no
// OpenBao credentials.
func Boot(ctx context.Context, req Request) (*Booted, error) {
	src, err := Source()
	if err != nil {
		return nil, err
	}
	if src == SourceEnv {
		cfg, err := config.New()
		if err != nil {
			return nil, err
		}
		return &Booted{Config: cfg, Secrets: FromEnv()}, nil
	}
	var client *openbao.Client
	if len(req) > 0 {
		ob := config.OpenBaoFromEnv()
		client, err = openbao.New(openbao.Config{
			Address:      ob.Address,
			RoleID:       ob.RoleID,
			SecretID:     ob.SecretID,
			SecretIDFile: ob.SecretIDFile,
			CACertFile:   ob.CACertFile,
			Mount:        ob.Mount,
		})
		if err != nil {
			return nil, err
		}
	}
	mount := strings.TrimSpace(os.Getenv("OPENBAO_KV_MOUNT"))
	if mount == "" {
		mount = DefaultMount
	}
	var kv KVReader
	if client != nil {
		kv = client
	}
	s, err := Load(ctx, kv, mount, req)
	if err != nil {
		return nil, err
	}
	cfg, err := config.NewWith(s.Getenv)
	if err != nil {
		return nil, err
	}
	return &Booted{Config: cfg, Secrets: s, OpenBao: client}, nil
}
