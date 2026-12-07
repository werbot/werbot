-- Sink kinds come from the kind registry (stage 33): any kind name, the
-- module kinds included; formats gain leef. CHECK (format <> 'cef' OR
-- kind = 'syslog') of 00402 stays; leef ↔ qradar is the registry's check.

-- +goose Up
ALTER TABLE audit_sink
  DROP CONSTRAINT audit_sink_kind_check,
  ADD CONSTRAINT audit_sink_kind_check CHECK (kind ~ '^[a-z][a-z0-9_]{0,31}$'),
  DROP CONSTRAINT audit_sink_format_check,
  ADD CONSTRAINT audit_sink_format_check CHECK (format IN ('ocsf', 'native', 'cef', 'leef'));

-- +goose Down
DELETE FROM audit_sink WHERE kind NOT IN ('webhook', 'syslog', 'otlp') OR format = 'leef';
ALTER TABLE audit_sink
  DROP CONSTRAINT audit_sink_kind_check,
  ADD CONSTRAINT audit_sink_kind_check CHECK (kind IN ('webhook', 'syslog', 'otlp')),
  DROP CONSTRAINT audit_sink_format_check,
  ADD CONSTRAINT audit_sink_format_check CHECK (format IN ('ocsf', 'native', 'cef'));
