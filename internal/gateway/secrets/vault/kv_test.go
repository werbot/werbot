package vault

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/secrets"
)

func TestKVVersions(t *testing.T) {
	f := newFake()
	f.kv["/v1/kv/app/db"] = map[string]any{"password": secretValue}
	f.mounts["kv"] = kvMount("kv", 1)
	p, _ := memProvider(f)
	auth, st := &fakeAuth{material: material}, jwtStore()
	st.KVMounts = map[string]int{"secret": 2, "kv": 1}
	v3 := refMain
	v3.Version = 3
	_, err := p.Fetch(t.Context(), st, v3, auth)
	require.NoError(t, err)
	_, err = p.Fetch(t.Context(), st, refMain, auth)
	require.NoError(t, err)
	v1 := refMain
	v1.Mount = "kv"
	v, err := p.Fetch(t.Context(), st, v1, auth)
	require.NoError(t, err)
	require.Equal(t, secretValue, string(v))
	var reads []seenReq // after the login, without the mount lookups
	for _, r := range f.requests()[1:] {
		if !strings.HasPrefix(r.path, "/v1/sys/") {
			reads = append(reads, r)
		}
	}
	require.Equal(t, "/v1/secret/data/app/db", reads[0].path)
	require.Equal(t, "version=3", reads[0].query)
	require.Empty(t, reads[1].query)
	require.Equal(t, "/v1/kv/app/db", reads[2].path)

	v1.Version = 2
	_, err = p.Fetch(t.Context(), st, v1, auth)
	require.ErrorIs(t, err, secrets.ErrNotFound)
	require.Equal(t, 1, f.count("GET /v1/kv/app/db"), "kv v1 with a version sends no read")
}

func TestKVAutodetect(t *testing.T) {
	f := newFake()
	f.kv["/v1/team/data/app/db"] = map[string]any{"data": map[string]any{"password": secretValue}}
	f.kv["/v1/old/app/db"] = map[string]any{"password": secretValue}
	f.mounts["team"] = kvMount("team", 2)
	f.mounts["old"] = map[string]any{"type": "kv", "path": "old/", "options": nil}
	f.mounts["pki"] = map[string]any{"type": "pki", "path": "pki/"}
	f.kv["/v1/pki/app/db"] = map[string]any{"password": secretValue} // must not be read as kv v1
	f.on["GET /v1/sys/internal/ui/mounts/down"] = func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusInternalServerError, nil) }
	p, _ := memProvider(f)
	auth, st := &fakeAuth{material: material}, jwtStore()
	at := func(mount string) secrets.Ref { r := refMain; r.Mount = mount; return r }
	for range 2 {
		v, err := p.Fetch(t.Context(), st, at("team"), auth)
		require.NoError(t, err)
		require.Equal(t, secretValue, string(v))
	}
	require.Equal(t, 1, f.count("GET /v1/sys/internal/ui/mounts/team"))
	v, err := p.Fetch(t.Context(), st, at("old"), auth)
	require.NoError(t, err)
	require.Equal(t, secretValue, string(v))
	_, err = p.Fetch(t.Context(), st, at("pki"), auth)
	require.ErrorIs(t, err, secrets.ErrNotFound)
	_, err = p.Fetch(t.Context(), st, at("down"), auth)
	require.ErrorIs(t, err, secrets.ErrUnavailable)
}

// TestReservedMountsRefused: a reference never reads Vault's own paths,
// listed in kv_mounts or not (Ruling T6-a).
func TestReservedMountsRefused(t *testing.T) {
	for _, mount := range []string{"auth", "sys", "identity", "cubbyhole", "SYS", "Auth"} {
		for _, listed := range []bool{true, false} {
			f := newFake()
			f.mounts[mount] = map[string]any{"type": "kv", "options": map[string]any{"version": "1"}}
			p, rt := memProvider(f)
			st, ref := jwtStore(), refMain
			ref.Mount = mount
			if listed {
				st.KVMounts[mount] = 1
			}
			_, err := p.Fetch(t.Context(), st, ref, &fakeAuth{material: material})
			require.ErrorIs(t, err, secrets.ErrNotFound, mount)
			require.Empty(t, rt.hosts, "no request for mount %s", mount)
		}
	}
}

// TestKVMountsConfirmed: a mount, listed in kv_mounts or not, is read only
// after Vault reports a KV mount at exactly <mount>/ (Ruling T6-c). A
// namespace named like the mount is refused, so a namespace-prefixed path
// never reaches Vault's own endpoints.
func TestKVMountsConfirmed(t *testing.T) {
	const own = "/v1/child-ns/auth/token/lookup-self" // what a namespace prefix would route to
	for _, tc := range []struct {
		name    string
		answer  http.HandlerFunc // nil: the fake answers 404, no such mount
		ok      bool
		lookups int // over two fetches: a confirmed mount is looked up once
	}{
		{"kv", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]any{"data": kvMount("child-ns", 1)})
		}, true, 1},
		{"generic", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"type": "generic", "path": "child-ns/"}})
		}, true, 1},
		{"not kv", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"type": "token", "path": "child-ns/"}})
		}, false, 2},
		{"other path", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]any{"data": kvMount("other", 1)})
		}, false, 2},
		{"no path", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"type": "kv"}})
		}, false, 2},
		{"no mount 404", nil, false, 2},
		{"no mount 400", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusBadRequest, nil) }, false, 2},
		// Vault's usual answer for an unknown mount or a child namespace: each
		// fetch logs in once more (the token may be revoked), then refuses.
		{"403", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusForbidden, nil) }, false, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.kv[own] = map[string]any{"id": secretValue}
			if tc.answer != nil {
				f.on["GET /v1/sys/internal/ui/mounts/child-ns"] = tc.answer
			}
			p, _ := memProvider(f)
			st := jwtStore()
			st.KVMounts["child-ns"] = 1
			ref := secrets.Ref{Store: "main", Mount: "child-ns", Path: "auth/token/lookup-self", Key: "id"}
			for range 2 {
				_, err := p.Fetch(t.Context(), st, ref, &fakeAuth{material: material})
				if tc.ok {
					require.NoError(t, err)
					continue
				}
				require.ErrorIs(t, err, secrets.ErrNotFound)
				noLeak(t, err)
			}
			reads := 0
			if tc.ok {
				reads = 2
			}
			require.Equal(t, reads, f.count("GET "+own), "the path is read only after the mount is confirmed")
			require.Equal(t, tc.lookups, f.count("GET /v1/sys/internal/ui/mounts/child-ns"))
		})
	}
}

// TestKVMountsVersionWins: a confirmed mount listed in kv_mounts is read with
// the listed version, not with the one Vault reports.
func TestKVMountsVersionWins(t *testing.T) {
	f := newFake()
	f.mounts["team"] = kvMount("team", 2)
	f.kv["/v1/team/app/db"] = map[string]any{"password": secretValue}
	p, _ := memProvider(f)
	st, ref := jwtStore(), refMain
	st.KVMounts["team"] = 1
	ref.Mount = "team"
	v, err := p.Fetch(t.Context(), st, ref, &fakeAuth{material: material})
	require.NoError(t, err)
	require.Equal(t, secretValue, string(v))
	require.Zero(t, f.count("GET /v1/team/data/app/db"))
}
