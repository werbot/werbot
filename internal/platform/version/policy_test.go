package version

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

func TestGatewayPolicy(t *testing.T) {
	cases := []struct {
		name, server, override, min string
		ok, deprecated, unsupported []string
	}{
		{
			name: "server 1.5.0", server: "1.5.0", min: "1.3",
			ok:          []string{"1.5.0", "1.4.9", "1.6.0", "2.0.0", "2.3.0"},
			deprecated:  []string{"1.3.0", "1.3.7-rc.1"},
			unsupported: []string{"1.2.9", "dev", "", "1.5"},
		},
		{
			name: "server 1.3.0", server: "1.3.0", min: "1.1",
			ok: []string{"1.2.0", "1.2.9"}, deprecated: []string{"1.1.0", "1.1.1"}, unsupported: []string{"1.0.0"},
		},
		{
			name: "v prefix", server: "v1.5.2", min: "1.3",
			ok: []string{"v1.4.0"}, deprecated: []string{"v1.3.1+build"}, unsupported: []string{"v1.2.0"},
		},
		{name: "server 1.1.0", server: "1.1.0", min: "1.0", ok: []string{"1.0.0"}},
		{name: "server 1.2.0", server: "1.2.0", min: "1.0", ok: []string{"1.1.0"}, deprecated: []string{"1.0.0"}},
		{name: "server 2.0.0", server: "2.0.0", min: "2.0", ok: []string{"2.0.0", "2.0.1"}, unsupported: []string{"1.9.0"}},
		{
			name: "override 1.4.0", server: "1.5.0", override: "1.4.0", min: "1.4",
			ok: []string{"1.4.0", "1.5.0"}, unsupported: []string{"1.3.9"},
		},
		{
			name: "override 1.4.3", server: "1.5.0", override: "1.4.3", min: "1.4.3",
			ok: []string{"1.4.3"}, unsupported: []string{"1.4.2"},
		},
		{
			name: "override equals server minor", server: "1.3.0", override: "1.3.0", min: "1.3",
			ok: []string{"1.3.0"}, unsupported: []string{"1.2.9"},
		},
		{
			name: "override below server rule (O3 way out)", server: "1.3.0", override: "1.0.0", min: "1.0",
			ok: []string{"1.2.0"}, deprecated: []string{"1.0.0", "1.1.0"},
		},
		{
			name: "override below major", server: "2.0.0", override: "1.0.0", min: "1.0",
			ok: []string{"2.0.0"}, deprecated: []string{"1.9.0"},
		},
		{name: "override above server", server: "1.3.0", override: "1.9.0", min: "1.9", ok: []string{"1.9.0", "1.10.0"}, unsupported: []string{"1.3.0"}},
		{name: "bad override falls back to server", server: "1.5.0", override: "latest", min: "1.3", unsupported: []string{"1.2.0"}},
		{name: "dev server, no override", server: "dev", min: "", ok: []string{"1.0.0", "dev", ""}},
		{name: "dev server, override", server: "dev", override: "1.4.0", min: "1.4", ok: []string{"1.4.0", "1.4.1"}, unsupported: []string{"1.3.0", "dev"}},
		{name: "dev server, old override", server: "dev", override: "1.0.0", min: "1.0", ok: []string{"1.0.0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewGatewayPolicy(tc.server, tc.override)
			assert.Equal(t, tc.min, p.Min())
			for want, gws := range map[Status][]string{StatusOK: tc.ok, StatusDeprecated: tc.deprecated, StatusUnsupported: tc.unsupported} {
				for _, gw := range gws {
					assert.Equal(t, want, p.Status(gw), "gateway %q", gw)
				}
			}
		})
	}
}

func TestGatewayPolicyCheck(t *testing.T) {
	p := NewGatewayPolicy("1.5.0", "")

	require.NoError(t, p.Check("1.3.0"), "positive control: min minor passes")
	require.NoError(t, p.Check("1.5.0"))

	for gw, text := range map[string]string{
		"1.2.7": "gateway version 1.2 unsupported, minimum 1.3",
		"dev":   "gateway version dev unsupported, minimum 1.3",
		"":      "gateway version unknown unsupported, minimum 1.3",
	} {
		err := p.Check(gw)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "gateway %q", gw)
		assert.EqualError(t, err, text+": failed precondition", "gateway %q", gw)
	}

	assert.NoError(t, NewGatewayPolicy("dev", "").Check("dev"), "dev server: policy off")
	assert.NoError(t, NewGatewayPolicy("1.3.0", "1.0.0").Check("1.0.0"), "override lets v1.0 in")
}

func TestParse(t *testing.T) {
	for in, want := range map[string][3]int{
		"1.2.3": {1, 2, 3}, "v1.2.3": {1, 2, 3}, "1.2.3-rc.1": {1, 2, 3}, "1.2.3+b": {1, 2, 3}, "1.2.3-rc.1+b": {1, 2, 3},
	} {
		got, ok := parse(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "dev", "1", "1.2", "1.2.3.4", "1..3", "a.b.c", "1.2.x", "vv1.2.3", "1.-2.3", "99999999999999999999.0.0"} {
		_, ok := parse(in)
		assert.False(t, ok, in)
	}
}
