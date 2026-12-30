package supportview_test

import (
	"encoding/pem"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/supportview"
)

func TestHides(t *testing.T) {
	user, other, now, before := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	support := principal.Principal{UserID: user, Role: principal.RoleAdmin, SupportRequestID: &now}
	for name, c := range map[string]struct {
		p              principal.Principal
		owner, request *uuid.UUID
		want           bool
	}{
		"own, of this access":        {support, &user, &now, false},
		"own, of an earlier access":  {support, &user, &before, true},
		"own, as a regular member":   {support, &user, nil, true},
		"of somebody else":           {support, &other, nil, true},
		"of other support":           {support, &other, &before, true},
		"owner approves this access": {support, &other, &now, true},
		"of nobody":                  {support, nil, &now, true},
		"a regular member":           {principal.Principal{UserID: other}, &user, &now, false},
	} {
		assert.Equal(t, c.want, supportview.Hides(c.p, c.owner, c.request), name)
	}
}

func TestAddress(t *testing.T) {
	for in, want := range map[string]string{ //nolint:gosec // invented addresses
		"https://u:p@h:8443/p?token=x#f":       "https://h:8443",
		"https://token@h":                      "https://h",
		"https://h/services/T0/secret":         "https://h",
		"https://h?token=x":                    "https://h",
		"https://h#x":                          "https://h",
		"https://h.example.test:8443":          "https://h.example.test:8443",
		"https://[2001:db8::1]:8443/x":         "https://[2001:db8::1]:8443",
		"siem.example.test:6514":               "siem.example.test:6514",
		"[2001:db8::1]:6514":                   "[2001:db8::1]:6514",
		"u:p@siem.example.test:6514":           "siem.example.test:6514",
		"siem.example.test:6514/x?token=y":     "siem.example.test:6514",
		"siem.example.test:6514?u=https://x/y": "",
		"mailto:secret@h":                      "h",
		"WORD":                                 "WORD",
		"https://h:port/secret":                "",
		"https:///secret":                      "",
		"/secret":                              "",
		"":                                     "",
	} {
		assert.Equal(t, want, supportview.Address(in), in)
	}
}

func TestCutURL(t *testing.T) {
	for in, want := range map[string]string{ //nolint:gosec // invented addresses
		"https://u:p@h:8443/p?token=x#f":                "https://h:8443",
		"wss://h/p":                                     "wss://h",
		"https://h/p is down, see https://k/secret":     "https://h",
		"see https://u:p@h/p?token=x#f":                 "",
		`Post "https://u:p@h/p?token=x": refused`:       "",
		"error: https://h/secret":                       "",
		"error:https://h/secret":                        "",
		"/secret/https://h/secret":                      "",
		"jdbc:postgresql://h/db?password=x":             "",
		"db.example.test:5432":                          "db.example.test:5432",
		"a text, a/path?x=y#z and somebody@example.com": "a text, a/path?x=y#z and somebody@example.com",
		"": "",
	} {
		assert.Equal(t, want, supportview.CutURL(in), in)
	}
}

func TestCertificates(t *testing.T) {
	block := func(typ, text string) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: []byte(text)}))
	}
	one, two := block("CERTIFICATE", "one"), block("CERTIFICATE", "two")
	assert.Equal(t, one+two, supportview.Certificates("note: secret\n"+one+block("PRIVATE KEY", "secret")+two+"secret"))
	headers := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: map[string]string{"Comment": "secret"}, Bytes: []byte("one")})
	assert.Equal(t, one, supportview.Certificates(string(headers)+block("TRUSTED CERTIFICATE", "secret")+block("CERTIFICATE REQUEST", "secret")))
	assert.Empty(t, supportview.Certificates("secret"))
	assert.Empty(t, supportview.Certificates(""))
}
