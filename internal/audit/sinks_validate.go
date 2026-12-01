package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// Fixed texts: errors never hold a secret or a stored value (Ruling G10).
var (
	errStoredSecret = errors.New("sink secret cannot be opened")
	errStoredConfig = errors.New("sink config cannot be opened")
)

// maxHeaders bounds the JSON headers of an OTLP sink.
const maxHeaders = 8 << 10

func invalid(msg string) error { return fmt.Errorf("%s: %w", msg, apperr.ErrInvalidArgument) }

// secretOf parses the secret given for a sink of kind; nil for none.
// webhook: "whsec_…"; syslog: the PEM client certificate and key; otlp: a
// JSON object of headers.
func secretOf(kind, raw string) (*export.Secret, error) {
	switch {
	case raw == "":
		return nil, nil //nolint:nilnil // no secret
	case kind == "webhook":
		return &export.Secret{Current: raw}, nil
	case kind == "syslog":
		return &export.Secret{ClientCertPEM: raw}, nil
	}
	var h map[string]string
	if len(raw) > maxHeaders || json.Unmarshal([]byte(raw), &h) != nil {
		return nil, invalid("headers are invalid")
	}
	return &export.Secret{Headers: h}, nil
}

// validate checks in with sec by the rules delivery uses: export.Open
// (url, plain text only on loopback, TLS, ca_pem, syslog address, secret)
// plus the API rules.
func validate(in Sink, sec *export.Secret) error {
	switch {
	case in.Format == "cef" && in.Kind != "syslog":
		return invalid("cef format requires syslog")
	case hasUserinfo(in.Config.URL):
		return invalid("credentials in url are not allowed; use the secret")
	case in.Kind == "syslog" && !in.Config.TLS && sec != nil && sec.ClientCertPEM != "":
		return invalid("a client certificate needs tls")
	}
	cfg := export.SinkConfig{Kind: in.Kind, Config: in.Config}
	if sec != nil {
		cfg.Secret = *sec
	}
	if _, err := export.Open(cfg); err != nil {
		return invalid(err.Error()) // fixed texts: Open never echoes the input
	}
	return nil
}

func hasUserinfo(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.User != nil
}

// updatedSecret is the secret Update stores for in over the stored sink
// cur: fresh replaces the stored one; a new webhook secret keeps the stored
// one valid for 24 h. A new url of an OTLP sink with headers needs fresh
// headers: they are bearer secrets sent to that url (Ruling G4).
func (s *Sinks) updatedSecret(cur dbq.GetSinkForExportRow, in Sink, fresh *export.Secret) (*export.Secret, error) {
	if cur.Kind != in.Kind {
		return nil, invalid("sink kind cannot change")
	}
	stored, err := s.open(cur.SecretCiphertext, cur.KeyID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", err, apperr.ErrFailedPrecondition)
	}
	var old export.Config
	if json.Unmarshal(cur.Config, &old) != nil {
		return nil, fmt.Errorf("%w: %w", errStoredConfig, apperr.ErrFailedPrecondition)
	}
	sec := stored
	switch {
	case fresh != nil:
		sec = fresh
		if stored != nil && stored.Current != "" { // webhook rotation
			sec.Previous, sec.PreviousUntil = stored.Current, time.Now().Add(24*time.Hour)
		}
	case stored != nil && in.Kind == "otlp" && old.URL != in.Config.URL:
		return nil, invalid("changing the url needs the headers again")
	}
	return sec, validate(in, sec)
}

// seal is the sealed JSON of sec; nil for none.
func (s *Sinks) seal(sec *export.Secret) ([]byte, *string, error) {
	if sec == nil {
		return nil, nil, nil
	}
	raw, err := json.Marshal(sec)
	if err != nil {
		return nil, nil, err
	}
	ct, keyID, err := s.box.Seal(raw)
	if err != nil {
		return nil, nil, err
	}
	return ct, &keyID, nil
}

// open is the stored secret; nil for none.
func (s *Sinks) open(ct []byte, keyID *string) (*export.Secret, error) {
	if ct == nil {
		return nil, nil //nolint:nilnil // no secret
	}
	if keyID == nil {
		return nil, errStoredSecret
	}
	plain, err := s.box.Open(ct, *keyID)
	var sec export.Secret
	if err != nil || json.Unmarshal(plain, &sec) != nil {
		return nil, errStoredSecret
	}
	return &sec, nil
}
