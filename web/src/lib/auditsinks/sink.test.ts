import { expect, test } from 'vitest';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { AuditSinkSchema } from '#lib/gen/werbot/v1/audit_pb.js';
import { failingLong, failingNames, formatsFor, fromDraft, lagText, localDateTime, maxOctetsValid, toDraft, withKind } from './sink.js';

const HOUR = 3_600_000;

test('cef is offered only for syslog', () => {
	expect(formatsFor('webhook')).toEqual(['ocsf', 'native']);
	expect(formatsFor('otlp')).toEqual(['ocsf', 'native']);
	expect(formatsFor('syslog')).toEqual(['ocsf', 'native', 'cef']);
});

test('leaving syslog drops cef for the default format', () => {
	const d = withKind({ ...toDraft(), kind: 'syslog', format: 'cef' }, 'webhook');
	expect([d.kind, d.format]).toEqual(['webhook', 'ocsf']);
	expect(withKind({ ...toDraft(), format: 'native' }, 'otlp').format).toBe('native');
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
