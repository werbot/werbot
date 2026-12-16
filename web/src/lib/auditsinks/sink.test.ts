import { expect, test } from 'vitest';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { AuditSinkKindSchema, AuditSinkSchema } from '#lib/gen/werbot/v1/audit_pb.js';
import { GetFeaturesResponseSchema } from '#lib/gen/werbot/v1/system_pb.js';
import { auditSinkFields } from '#lib/ext/audit-sinks.js';
import { canDisable, disableInput, failingLong, failingNames, formatsFor, fromDraft, lagText, localDateTime, locked, maxOctetsValid, offeredKinds, toDraft, withKind } from './sink.js';

const HOUR = 3_600_000;

// ListSinkKinds of a server with one module kind
const KINDS = [
	create(AuditSinkKindSchema, { kind: 'otlp', formats: ['ocsf', 'native'] }),
	create(AuditSinkKindSchema, { kind: 'qradar', formats: ['leef'], feature: 'siem' }),
	create(AuditSinkKindSchema, { kind: 'syslog', formats: ['ocsf', 'native', 'cef'] }),
	create(AuditSinkKindSchema, { kind: 'webhook', formats: ['ocsf', 'native'] })
];

test('cef is offered only for syslog', () => {
	expect(formatsFor(KINDS, 'webhook')).toEqual(['ocsf', 'native']);
	expect(formatsFor(KINDS, 'otlp')).toEqual(['ocsf', 'native']);
	expect(formatsFor(KINDS, 'syslog')).toEqual(['ocsf', 'native', 'cef']);
	expect(formatsFor(KINDS, 'gone')).toEqual([]);
});

test('leaving syslog drops cef for the default format', () => {
	const d = withKind({ ...toDraft(), kind: 'syslog', format: 'cef' }, 'webhook', KINDS);
	expect([d.kind, d.format]).toEqual(['webhook', 'ocsf']);
	expect(withKind({ ...toDraft(), format: 'native' }, 'otlp', KINDS).format).toBe('native');
	expect(withKind({ ...toDraft(), format: 'native' }, 'qradar', KINDS).format).toBe('leef');
});

test('the core kinds come first in their own order, then module kinds by name', () => {
	const kinds = [...KINDS, create(AuditSinkKindSchema, { kind: 'elastic', formats: ['ocsf'], feature: 'siem' })];
	const f = create(GetFeaturesResponseSchema, { features: ['siem'], status: 'valid' });
	expect(offeredKinds(kinds, f).map((k) => k.kind)).toEqual(['webhook', 'syslog', 'otlp', 'elastic', 'qradar']);
});

test('a stored module sink round-trips through its fields unchanged', () => {
	auditSinkFields.x_kind = [
		{ key: 'url', label: () => 'URL', type: 'text' },
		{ key: 'port', label: () => 'Port', type: 'text' }
	];
	try {
		const stored = '{"url": "https://siem.example.test", "port": 8088, "extra": true}';
		const d = toDraft(create(AuditSinkSchema, { kind: 'x_kind', format: 'native', configJson: stored, config: {} }));
		const edited = { ...d, values: { ...d.values, port: '8088' }, name: 'renamed' };
		expect(fromDraft(edited).sink.configJson).toBe(JSON.stringify(JSON.parse(stored)));
	} finally {
		delete auditSinkFields.x_kind;
	}
});

test('unlicensed and expired module kinds are not offered and lock their sinks', () => {
	const f = (features: string[], status = 'valid') => create(GetFeaturesResponseSchema, { features, status });
	const names = (k: typeof KINDS) => k.map((x) => x.kind);
	expect(names(offeredKinds(KINDS, f([])))).toEqual(['webhook', 'syslog', 'otlp']);
	expect(names(offeredKinds(KINDS, f(['siem'])))).toEqual(['webhook', 'syslog', 'otlp', 'qradar']);
	expect(names(offeredKinds(KINDS, f(['siem'], 'expired')))).toEqual(['webhook', 'syslog', 'otlp']);
	expect(locked('qradar', KINDS, f(['siem']))).toBe(false);
	expect(locked('qradar', KINDS, f(['siem'], 'expired'))).toBe(true);
	expect(locked('qradar', KINDS, f([]))).toBe(true);
	expect(locked('gone', KINDS, f(['siem']))).toBe(true);
	expect(locked('webhook', [], f([], 'expired'))).toBe(false);
});

test('a module sink keeps config_json and sends no core config', () => {
	const s = create(AuditSinkSchema, { id: 'i1', name: 'q', kind: 'x_kind', format: 'native', categories: ['audit'], configJson: '{"site": "eu"}', config: {} });
	const d = toDraft(s);
	expect(d).toMatchObject({ kind: 'x_kind', configJson: '{"site": "eu"}', values: { site: 'eu' } });
	const input = fromDraft({ ...d, configJson: ' {"site":"us"} ', secret: ' k3y ' });
	expect(input.sink).toMatchObject({ kind: 'x_kind', configJson: '{"site":"us"}', config: {} });
	expect(input.secret).toBe('k3y');
	expect(fromDraft(toDraft()).sink.configJson).toBeUndefined();
});

test('a module kind with fields builds config_json from them', () => {
	auditSinkFields.x_kind = [
		{ key: 'site', label: () => 'Site', type: 'select', options: ['eu', 'us'], default: 'eu' },
		{ key: 'key', label: () => 'Key', type: 'text', secret: true }
	];
	try {
		const d = withKind(toDraft(), 'x_kind', [create(AuditSinkKindSchema, { kind: 'x_kind', formats: ['native'] })]);
		expect(d.values).toEqual({ site: 'eu' });
		expect(fromDraft(d).sink.configJson).toBe('{"site":"eu"}');
	} finally {
		delete auditSinkFields.x_kind;
	}
});

test('a secret field hidden by the values sends no secret', () => {
	auditSinkFields.x_kind = [
		{ key: 'auth', label: () => 'Auth', type: 'select', options: ['client_secret', 'federated'], default: 'client_secret' },
		{ key: 'secret', label: () => 'Secret', type: 'text', secret: true, when: (v) => v.auth !== 'federated' }
	];
	try {
		const d = { ...withKind(toDraft(), 'x_kind', [create(AuditSinkKindSchema, { kind: 'x_kind', formats: ['native'] })]), secret: ' s3cret ' };
		expect(fromDraft(d).secret).toBe('s3cret');
		const federated = fromDraft({ ...d, values: { auth: 'federated' } });
		expect([federated.secret, federated.sink.configJson]).toEqual(['', '{"auth":"federated"}']);
	} finally {
		delete auditSinkFields.x_kind;
	}
});

test('max_octets is empty (8192) or a whole number from 2048 to 65536', () => {
	for (const ok of ['', ' ', '2048', '8192', '65536']) expect(maxOctetsValid(ok), ok).toBe(true);
	for (const bad of ['2047', '65537', '0', '-1', '1.5', 'abc', '4k']) expect(maxOctetsValid(bad), bad).toBe(false);
});

test('a new sink is an enabled webhook in ocsf with the audit and sessions categories', () => {
	expect(toDraft()).toMatchObject({ kind: 'webhook', format: 'ocsf', enabled: true, categories: ['audit', 'sessions'], secret: '', maxOctets: '' });
});

test('draft keeps a stored sink; the secret field stays empty', () => {
	const s = create(AuditSinkSchema, {
		id: 'i1', name: 'siem', kind: 'syslog', format: 'cef', categories: ['queries'], enabled: false, hasSecret: true,
		config: { address: 'siem.example.com:6514', tls: true, caPem: 'PEM', maxOctets: 4096 }
	});
	const d = toDraft(s);
	expect(d).toMatchObject({ name: 'siem', kind: 'syslog', format: 'cef', categories: ['queries'], enabled: false, address: 'siem.example.com:6514', tls: true, caPem: 'PEM', maxOctets: '4096', secret: '' });
});

test('fromDraft always sends enabled and only the fields of the kind', () => {
	const web = fromDraft({ ...toDraft(), name: ' hook ', url: ' https://siem/x ', address: 'stale:1', enabled: false });
	expect(web.sink).toMatchObject({ name: 'hook', kind: 'webhook', enabled: false, config: { url: 'https://siem/x', address: '', tls: false, maxOctets: 0 } });
	expect(web.secret).toBe('');
	const sys = fromDraft({ ...toDraft(), kind: 'syslog', url: 'stale', address: ' h:6514 ', tls: true, maxOctets: '4096', secret: 'PEM' });
	expect(sys.sink.config).toMatchObject({ url: '', address: 'h:6514', tls: true, maxOctets: 4096 });
	expect(sys.secret).toBe('PEM');
	expect(fromDraft({ ...toDraft(), kind: 'syslog', maxOctets: '' }).sink.config?.maxOctets).toBe(0);
});

test('a sink is failing long after one hour of failure, not before and not when disabled', () => {
	const now = new Date('2026-12-01T12:00:00Z');
	const since = (ms: number) => create(AuditSinkSchema, { enabled: true, failingSince: timestampFromDate(new Date(now.getTime() - ms)) });
	expect(failingLong(since(2 * HOUR), now)).toBe(true);
	expect(failingLong(since(HOUR / 2), now)).toBe(false);
	expect(failingLong(create(AuditSinkSchema, { enabled: true }), now)).toBe(false);
	expect(failingLong({ ...since(2 * HOUR), enabled: false }, now)).toBe(false);
});

test('lag reads as a duration', () => {
	expect(lagText(create(AuditSinkSchema, { lagSeconds: 3_900n }))).toBe('1h5m');
	expect(lagText(create(AuditSinkSchema, { lagSeconds: 0n }))).toBe('0s');
});

test('failing names list only the sinks failing for over an hour', () => {
	const now = new Date('2026-12-01T12:00:00Z');
	const at = (ms: number) => timestampFromDate(new Date(now.getTime() - ms));
	const sinks = [
		create(AuditSinkSchema, { name: 'a', enabled: true, failingSince: at(2 * HOUR) }),
		create(AuditSinkSchema, { name: 'b', enabled: true, failingSince: at(HOUR / 2) }),
		create(AuditSinkSchema, { name: 'c', enabled: true })
	];
	expect(failingNames(sinks, now)).toEqual(['a']);
});

test('datetime-local value is local time to the minute', () => {
	expect(localDateTime(new Date(2026, 0, 5, 7, 3, 59))).toBe('2026-01-05T07:03');
});

test('disableInput is the listed sink as stored, disabled, without a secret', () => {
	const s = create(AuditSinkSchema, {
		id: 'i1', name: 'splunk', kind: 'splunk_hec', format: 'native', categories: ['sessions', 'audit'], enabled: true, hasSecret: true,
		config: {}, configJson: '{"url": "https://splunk.example.test", "ack": true}', lastError: 'feature not licensed'
	});
	const input = disableInput(s);
	expect(input.secret).toBe('');
	expect(input.sink).toEqual({ id: 'i1', name: 'splunk', kind: 'splunk_hec', format: 'native', categories: ['sessions', 'audit'], config: s.config,
		configJson: '{"url": "https://splunk.example.test", "ack": true}', enabled: false });
});

test('only an enabled module sink of an expired license can be disabled', () => {
	const f = (features: string[], status: string) => create(GetFeaturesResponseSchema, { features, status });
	const sink = (kind: string, enabled = true) => create(AuditSinkSchema, { kind, enabled });
	expect(canDisable(sink('qradar'), KINDS, f(['siem'], 'expired'))).toBe(true);
	expect(canDisable(sink('qradar', false), KINDS, f(['siem'], 'expired')), 'already disabled').toBe(false);
	expect(canDisable(sink('qradar'), KINDS, f(['siem'], 'valid')), 'licensed: the form edits it').toBe(false);
	expect(canDisable(sink('qradar'), KINDS, f([], 'expired')), 'not in the license').toBe(false);
	expect(canDisable(sink('qradar'), KINDS, f([], 'none')), 'unlicensed').toBe(false);
	expect(canDisable(sink('gone'), KINDS, f(['siem'], 'expired')), 'kind not installed').toBe(false);
	expect(canDisable(sink('webhook'), KINDS, f([], 'expired')), 'core kind').toBe(false);
});
