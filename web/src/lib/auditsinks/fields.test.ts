import { expect, test } from 'vitest';
import { auditSinkFields } from '#lib/ext/audit-sinks.js';
import { buildConfigJSON, rows, shown, type AuditSinkField } from './fields.js';

const label = () => '';
const fields: AuditSinkField[] = [
	{ key: 'url', label, type: 'text' },
	{ key: 'index', label, type: 'text' },
	{ key: 'token', label, type: 'text', secret: true },
	{ key: 'subject', label, type: 'hint', hint: (id) => 'module:audit_sink:' + id },
	{ key: 'ack', label, type: 'switch' },
	{ key: 'tags', label, type: 'tags' }
];

// holds for the core (no kinds) and for an edition's overlay of #lib/ext/audit-sinks
test('every module kind has unique field keys and at most one secret field', () => {
	for (const [kind, list] of Object.entries(auditSinkFields)) {
		expect(new Set(list.map((f) => f.key)).size, kind).toBe(list.length);
		expect(list.filter((f) => f.secret).length, kind).toBeLessThanOrEqual(1);
	}
});

test('buildConfigJSON skips secret, hint and empty fields', () => {
	expect(buildConfigJSON(fields, { url: 'https://siem.example.test', index: '', token: 't0ken', subject: 'x', tags: [] })).toBe(
		'{"url":"https://siem.example.test"}'
	);
});

test('buildConfigJSON keeps false and lists; unknown keys are dropped', () => {
	expect(JSON.parse(buildConfigJSON(fields, { ack: false, tags: ['a', 'b'], index: 'main', extra: 'x' }))).toEqual({
		index: 'main',
		ack: false,
		tags: ['a', 'b']
	});
	expect(buildConfigJSON([], {})).toBe('{}');
	expect(buildConfigJSON(fields, { tags: ' a, ,b ' })).toBe('{"tags":["a","b"]}');
});

test('buildConfigJSON keeps the stored config: unknown keys, key order and value types', () => {
	const schema: AuditSinkField[] = [
		{ key: 'url', label, type: 'text' },
		{ key: 'port', label, type: 'text' },
		{ key: 'ack', label, type: 'switch' },
		{ key: 'index', label, type: 'text' },
		{ key: 'token', label, type: 'text', secret: true }
	];
	const stored = { url: 'https://siem.example.test', extra: { x: 1 }, port: 8088, ack: true };
	// the form edits text fields as strings
	const values = { ...stored, port: '8088' };
	expect(buildConfigJSON(schema, values, stored)).toBe(JSON.stringify(stored));
	expect(JSON.parse(buildConfigJSON(schema, { ...values, port: ' 9000 ', index: 'main' }, stored))).toEqual({ ...stored, port: 9000, index: 'main' });
	expect(JSON.parse(buildConfigJSON(schema, { ...values, port: '' }, stored))).toEqual({ url: 'https://siem.example.test', extra: { x: 1 }, ack: true });
	expect(JSON.parse(buildConfigJSON(schema, { ...values, port: 'abc' }, stored)).port).toBe('abc');
	expect(JSON.parse(buildConfigJSON([{ key: 'max', label, type: 'text', default: 8192 }], { max: '4096' })).max).toBe(4096);
});

test('shown keeps the fields without when and those whose when answers true', () => {
	const list: AuditSinkField[] = [
		{ key: 'auth', label, type: 'select' },
		{ key: 'secret', label, type: 'text', secret: true, when: (v) => v.auth !== 'federated' },
		{ key: 'subject', label, type: 'hint', when: (v) => v.auth === 'federated' }
	];
	expect(shown(list, { auth: 'client_secret' }).map((f) => f.key)).toEqual(['auth', 'secret']);
	expect(shown(list, { auth: 'federated' }).map((f) => f.key)).toEqual(['auth', 'subject']);
});

test('rows pairs consecutive half fields; other fields and a lone half field get a row of their own', () => {
	const f = (key: string, half?: boolean): AuditSinkField => ({ key, label, type: 'text', half });
	const keys = (list: AuditSinkField[]) => rows(list).map((r) => r.map((x) => x.key).join('|'));
	expect(keys([f('url'), f('a', true), f('b', true), f('c', true), f('d'), f('e', true), f('g', true)])).toEqual(['url', 'a|b', 'c', 'd', 'e|g']);
	expect(keys([])).toEqual([]);
});
