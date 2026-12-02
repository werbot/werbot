package vault

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/werbot/werbot/sdk/secrets"
)

// read returns the string value of ref.Key: KV v2 reads <mount>/data/<path>
// (?version=N), KV v1 reads <mount>/<path>. A missing, deleted or non-string
// value is ErrNotFound.
func (e *entry) read(ctx context.Context, store secrets.Store, ref secrets.Ref, tok string) ([]byte, error) {
	version, err := e.kvVersion(ctx, store, ref.Mount, tok)
	if err != nil {
		return nil, err
	}
	r := request{op: "read", method: http.MethodGet, path: ref.Mount + "/" + ref.Path, token: tok, read: true}
	switch {
	case version == 1 && ref.Version > 0:
		return nil, fmt.Errorf("%w: vault version on kv v1", secrets.ErrNotFound)
	case version == 2:
		r.path = ref.Mount + "/data/" + ref.Path
		if ref.Version > 0 {
			r.query = url.Values{"version": {strconv.Itoa(ref.Version)}}
		}
	}
	s, err := e.call(ctx, r)
	if err != nil {
		return nil, err
	}
	data := s.Data
	if version == 2 {
		data, _ = s.Data["data"].(map[string]any) // nil for a deleted or destroyed version
	}
	v, ok := data[ref.Key].(string)
	if !ok {
		return nil, fmt.Errorf("%w: vault key", secrets.ErrNotFound)
	}
	return []byte(v), nil
}

// reservedMounts are Vault's own paths, never KV: a reference must not read
// the gateway's token or identity material through them (Ruling T6-a).
var reservedMounts = []string{"auth", "sys", "identity", "cubbyhole"}

func reservedMount(m string) bool { return slices.Contains(reservedMounts, strings.ToLower(m)) }

// kvVersion is the KV version of mount. Every mount, listed in kv_mounts or
// not, is first confirmed once through sys/internal/ui/mounts/<mount> and
// kept in memory with the detected version (Ruling T6-c); the version is the
// kv_mounts value when listed, else the detected one.
func (e *entry) kvVersion(ctx context.Context, store secrets.Store, mount, tok string) (int, error) {
	e.mu.Lock()
	detected, ok := e.mounts[mount]
	e.mu.Unlock()
	if !ok {
		var err error
		if detected, err = e.confirmMount(ctx, mount, tok); err != nil {
			return 0, err
		}
		e.mu.Lock()
		e.mounts[mount] = detected
		e.mu.Unlock()
	}
	if v := store.KVMounts[mount]; v == 1 || v == 2 {
		return v, nil
	}
	return detected, nil
}

// confirmMount accepts mount only when Vault reports a KV (or generic) mount
// at exactly <mount>/: a namespace or any other backend under that name is
// ErrNotFound, so a reference never reaches Vault's own paths through a
// namespace prefix. It returns the mount's KV version.
func (e *entry) confirmMount(ctx context.Context, mount, tok string) (int, error) {
	s, err := e.call(ctx, request{op: "mount lookup", method: http.MethodGet, path: "sys/internal/ui/mounts/" + mount, token: tok, read: true, lookup: true})
	if err != nil {
		return 0, err
	}
	if typ := s.Data["type"]; (typ != "kv" && typ != "generic") || s.Data["path"] != mount+"/" {
		return 0, fmt.Errorf("%w: vault mount is not kv", secrets.ErrNotFound)
	}
	if opts, _ := s.Data["options"].(map[string]any); opts["version"] == "2" {
		return 2, nil
	}
	return 1, nil
}
