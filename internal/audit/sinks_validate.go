package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/orglife/orgkey"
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

// checkUpdate checks in, with its stored config, against its kind k and returns
// its new secret raw sealed, nil when the stored sink cur of org keeps its own. A
// sink that is or goes off and changes nothing its kind checks opens no secret.
func (s *Sinks) checkUpdate(ctx context.Context, org uuid.UUID, k sdk.AuditSinkKind, cur dbq.GetSinkForExportRow, in Sink,
	config []byte, raw string) ([]byte, *string, error) {
	if raw == "" && !in.Enabled && in.Format == cur.Format && sameJSON(cur.Config, config) {
		return nil, nil, nil
	}
	sec, err := s.updatedSecret(ctx, org, cur, in, config, raw)
	if err == nil {
		err = s.validate(k, in.Format, config, sec)
	}
	if err != nil || raw == "" {
		return nil, nil, err
	}
	return s.seal(ctx, org, in.ID.String(), sec)
}

// updatedSecret is the secret Update validates in with over the stored sink
// cur of org, of the same kind; raw is the request's secret, config in's stored
// config. A module sink keeps its secret only while its config means the
// same: a bearer secret never follows a new endpoint (Ruling G3).
func (s *Sinks) updatedSecret(ctx context.Context, org uuid.UUID, cur dbq.GetSinkForExportRow, in Sink, config []byte, raw string) ([]byte, error) {
	if coreKind(cur.Kind) {
		sec, err := s.coreSecret(ctx, org, cur, in, raw)
		if err != nil || sec == nil {
			return nil, err
		}
		return json.Marshal(sec)
	}
	if raw != "" {
		return []byte(raw), nil
	}
	stored, err := export.OpenSecret(ctx, s.keys, org, cur)
	switch {
	case err != nil:
		return nil, s.storedErr(ctx, org, err)
	case stored != nil && !sameJSON(cur.Config, config):
		return nil, invalid("changing the config needs the secret again")
	}
	return stored, nil
}

// coreSecret is the secret of a core sink of org: a fresh one replaces the stored
// one, which a webhook keeps valid for 24 h unless it is lost. A new url of an OTLP sink with headers needs fresh headers:
// they are bearer secrets sent to that url (Ruling G4).
func (s *Sinks) coreSecret(ctx context.Context, org uuid.UUID, cur dbq.GetSinkForExportRow, in Sink, raw string) (*export.Secret, error) {
	fresh, err := secretOf(in.Kind, raw)
	if err != nil {
		return nil, err
	}
	old, err := export.StoredConfig(ctx, s.keys, org, cur)
	switch {
	case err != nil && (fresh == nil || !lost(err)):
		return nil, s.storedErr(ctx, org, err)
	case fresh != nil:
		if old.Secret.Current != "" { // only a webhook has it
			fresh.Previous, fresh.PreviousUntil = old.Secret.Current, time.Now().Add(24*time.Hour)
		}
		return fresh, nil
	case cur.SecretCiphertext == nil:
		return nil, nil //nolint:nilnil // no secret
	case in.Kind == "otlp" && old.Config.URL != in.Config.URL:
		return nil, invalid("changing the url needs the headers again")
	}
	return &old.Secret, nil
}

// lost reports whether err means that the stored secret can never be opened
// again, not that only its key was not read.
func lost(err error) bool {
	return errors.Is(err, export.ErrSecret) && !errors.Is(err, export.ErrKeyUnavailable)
}

// What a caller learns when the data key of the organization cannot be used: the
// database did not give it, or it is wrong or wrapped with an installation key
// this server does not have. A new secret does not help with the second one.
var (
	errKeyUnread = fmt.Errorf("the data key of the organization could not be read: %w", apperr.ErrUnavailable)
	errKeyBroken = fmt.Errorf("the encryption key of the organization cannot be read; ask the operator: %w", apperr.ErrFailedPrecondition)
)

// storedErr is err of the stored config or secret of a sink of org for the caller
// of Update: Unavailable when only the key was not read, a retry may work, else
// FailedPrecondition. A lost secret has to be given again, unless the data key of
// org cannot be used: then no secret can be sealed either.
func (s *Sinks) storedErr(ctx context.Context, org uuid.UUID, err error) error {
	switch {
	case errors.Is(err, export.ErrKeyUnavailable):
		return fmt.Errorf("%w: %w", err, apperr.ErrUnavailable)
	case !lost(err):
		return fmt.Errorf("%w: %w", err, apperr.ErrFailedPrecondition)
	}
	// Only a check of the data key: it creates none, and nothing is opened with it.
	_, keyErr := s.keys.OpenAEAD(ctx, org, "audit-sink-check", uuid.Nil)
	switch {
	case keyErr == nil, errors.Is(keyErr, orgkey.ErrNoKey):
		return fmt.Errorf("%w; enter the whole secret again: %w", err, apperr.ErrFailedPrecondition)
	case orgkey.Unavailable(keyErr):
		return errKeyUnread
	}
	return errKeyBroken
}

// sameJSON reports whether a and b are the same JSON value.
func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// seal is the secret of sink (its id, or the name of a new one) sealed with the
// key of org, nil for none. Update calls it inside its transaction. That is safe:
// the keys have connections of their own, and the transaction neither inserts the
// organization nor holds its row, which is all a new key waits for (package
// orgkey).
func (s *Sinks) seal(ctx context.Context, org uuid.UUID, sink string, secret []byte) ([]byte, *string, error) {
	if len(secret) == 0 {
		return nil, nil, nil
	}
	ct, keyID, err := s.keys.Seal(ctx, org, secret)
	switch {
	case err == nil:
		return ct, &keyID, nil
	case errors.Is(err, context.Canceled):
		return nil, nil, err
	}
	slog.WarnContext(ctx, "audit sink secret not sealed", "org_id", org, "sink", sink, "err", err)
	if orgkey.Unavailable(err) {
		return nil, nil, errKeyUnread
	}
	return nil, nil, errKeyBroken
}
