package openbao

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// Secret is the latest version of one KV v2 entry.
type Secret struct {
	Path    string
	Version int
	Fields  map[string]string
}

// ReadKV returns the latest version of a KV v2 entry at mount/path. found is
// false when the entry does not exist or its latest version is deleted.
// Every field must be a string.
func (c *Client) ReadKV(ctx context.Context, mount, path string) (secret Secret, found bool, err error) {
	errb := clientErr("read_kv").With("kv_path", path)
	mount = strings.Trim(mount, "/")
	if mount == "" || path == "" || strings.Contains(path, "..") {
		return Secret{}, false, errb.Code(pkgErrors.CodeInvalidConfig).Errorf("KV mount and path are required")
	}
	var data struct {
		Data     map[string]json.RawMessage `json:"data"`
		Metadata struct {
			Version      int    `json:"version"`
			DeletionTime string `json:"deletion_time"`
			Destroyed    bool   `json:"destroyed"`
		} `json:"metadata"`
	}
	status, err := c.call(ctx, http.MethodGet, mount+"/data/"+escapePath(path), nil, &data)
	if status == http.StatusNotFound {
		return Secret{}, false, nil
	}
	if err != nil {
		return Secret{}, false, err
	}
	if data.Metadata.Destroyed || data.Metadata.DeletionTime != "" || data.Data == nil {
		return Secret{}, false, nil
	}
	fields := make(map[string]string, len(data.Data))
	for name, raw := range data.Data {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return Secret{}, false, errb.Code(pkgErrors.CodeDecodeFailed).With("field", name).
				Errorf("KV field is not a string")
		}
		fields[name] = v
	}
	return Secret{Path: path, Version: data.Metadata.Version, Fields: fields}, true, nil
}

func escapePath(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// KVExists reports whether a KV v2 entry has a live latest version, reading
// only its metadata, never its values.
func (c *Client) KVExists(ctx context.Context, mount, path string) (bool, error) {
	errb := clientErr("kv_exists").With("kv_path", path)
	mount = strings.Trim(mount, "/")
	if mount == "" || path == "" || strings.Contains(path, "..") {
		return false, errb.Code(pkgErrors.CodeInvalidConfig).Errorf("KV mount and path are required")
	}
	var data struct {
		CurrentVersion int `json:"current_version"`
		Versions       map[string]struct {
			DeletionTime string `json:"deletion_time"`
			Destroyed    bool   `json:"destroyed"`
		} `json:"versions"`
	}
	status, err := c.call(ctx, http.MethodGet, mount+"/metadata/"+escapePath(path), nil, &data)
	if status == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	v, ok := data.Versions[strconv.Itoa(data.CurrentVersion)]
	return data.CurrentVersion > 0 && ok && v.DeletionTime == "" && !v.Destroyed, nil
}
