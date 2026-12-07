package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// Bounds of the JSON a sink takes: the headers of an OTLP sink and the
// config_json of a module kind.
const (
	maxHeaders    = 8 << 10
	maxConfigJSON = 16 << 10
)

func invalid(msg string) error { return fmt.Errorf("%s: %w", msg, apperr.ErrInvalidArgument) }

// coreKind reports whether kind is a core kind: its config is the JSON of
// export.Config and its secret the JSON of export.Secret. Any other kind is
// a module kind: config_json and the raw secret (Ruling C14).
func coreKind(kind string) bool { return kind == "webhook" || kind == "syslog" || kind == "otlp" }

// secretOf parses the secret given for a sink of a core kind; nil for none.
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

// secretBytes is the secret given for a sink of kind as its kind validates
// and delivers with it: the JSON of secretOf for a core kind, the raw bytes
// for a module kind; nil for none.
func secretBytes(kind, raw string) ([]byte, error) {
	switch {
	case raw == "":
		return nil, nil
	case !coreKind(kind):
		return []byte(raw), nil
	}
	sec, err := secretOf(kind, raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(sec)
}

// configOf is the stored config of in: the JSON of Config for a core kind,
// the config_json object, compacted, for a module kind.
func configOf(in Sink) (json.RawMessage, error) {
	if coreKind(in.Kind) {
		if len(in.ConfigJSON) > 0 {
			return nil, invalid("config_json is only for module sink kinds")
		}
		return json.Marshal(in.Config)
	}
	if in.Config != (export.Config{}) {
		return nil, invalid("config is only for webhook, syslog and otlp")
	}
	var obj map[string]json.RawMessage
	var out bytes.Buffer
	if len(in.ConfigJSON) > maxConfigJSON || json.Unmarshal(in.ConfigJSON, &obj) != nil || obj == nil ||
		json.Compact(&out, in.ConfigJSON) != nil {
		return nil, invalid("config_json must be a JSON object of at most 16384 bytes")
	}
	return out.Bytes(), nil
}

// newConfig is the stored config and secret of a new sink in of kind k,
// checked by k.
func (s *Sinks) newConfig(k sdk.AuditSinkKind, in Sink, secret string) (config, sec []byte, err error) {
	if config, err = configOf(in); err != nil {
		return nil, nil, err
	}
	if sec, err = secretBytes(in.Kind, secret); err != nil {
		return nil, nil, err
	}
	return config, sec, s.validate(k, in.Format, config, sec)
}

// validate checks format, the stored config and the secret of a sink by its
// kind k: for a core kind the rules delivery uses plus the API rules
// (export.CoreKinds). A kind's error never holds the input.
func (s *Sinks) validate(k sdk.AuditSinkKind, format string, config, secret []byte) error {
	if !slices.Contains(k.Formats, format) {
		return s.formatErr(k.Kind, format)
	}
	if err := k.Validate(config, secret); err != nil {
		return invalid(err.Error())
	}
	return nil
}

// formatErr refuses format for kind: it names the kind a format of exactly
// one kind requires.
func (s *Sinks) formatErr(kind, format string) error {
	var with []string
	for _, k := range s.kinds.List() {
		if slices.Contains(k.Formats, format) {
			with = append(with, k.Kind)
		}
	}
	if len(with) == 1 {
		return invalid(format + " format requires " + with[0])
	}
	return invalid("format " + format + " is not supported by sink kind " + kind)
}

// updatedSecret is the secret Update validates in with over the stored sink
// cur of the same kind; raw is the request's secret, config in's stored
// config. A module sink keeps its secret only while its config means the
// same: a bearer secret never follows a new endpoint (Ruling G3).
func (s *Sinks) updatedSecret(cur dbq.GetSinkForExportRow, in Sink, config []byte, raw string) ([]byte, error) {
	if coreKind(cur.Kind) {
		sec, err := s.coreSecret(cur, in, raw)
		if err != nil || sec == nil {
			return nil, err
		}
		return json.Marshal(sec)
	}
	if raw != "" {
		return []byte(raw), nil
	}
	stored, err := export.OpenSecret(s.box, cur)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: %w", err, apperr.ErrFailedPrecondition)
	case stored != nil && !sameJSON(cur.Config, config):
		return nil, invalid("changing the config needs the secret again")
	}
	return stored, nil
}

// coreSecret is the secret of a core sink: a fresh one replaces the stored
// one; a new webhook secret keeps the stored one valid for 24 h. A new url
// of an OTLP sink with headers needs fresh headers: they are bearer secrets
// sent to that url (Ruling G4).
func (s *Sinks) coreSecret(cur dbq.GetSinkForExportRow, in Sink, raw string) (*export.Secret, error) {
	fresh, err := secretOf(in.Kind, raw)
	if err != nil {
		return nil, err
	}
	old, err := export.StoredConfig(s.box, cur)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", err, apperr.ErrFailedPrecondition)
	}
	var stored *export.Secret
	if cur.SecretCiphertext != nil {
		stored = &old.Secret
	}
	switch {
	case fresh != nil:
		if stored != nil && stored.Current != "" { // webhook rotation
			fresh.Previous, fresh.PreviousUntil = stored.Current, time.Now().Add(24*time.Hour)
		}
		return fresh, nil
	case stored != nil && in.Kind == "otlp" && old.Config.URL != in.Config.URL:
		return nil, invalid("changing the url needs the headers again")
	}
	return stored, nil
}

// sameJSON reports whether a and b are the same JSON value.
func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// seal is the sealed secret, nil for none.
func (s *Sinks) seal(secret []byte) ([]byte, *string, error) {
	if len(secret) == 0 {
		return nil, nil, nil
	}
	ct, keyID, err := s.box.Seal(secret)
	if err != nil {
		return nil, nil, err
	}
	return ct, &keyID, nil
}
