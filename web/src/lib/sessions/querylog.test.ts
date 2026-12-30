import { expect, test } from 'vitest';
import { decisionTone, distinct, fileColumns, filterQueryLog, httpColumns, httpDetails, parseQueryLog, queryLogPage, verifiedBanner, type QueryLogEntry } from './querylog';

const e = (o: Partial<QueryLogEntry>): QueryLogEntry => ({ t: 0, kind: 'query', ...o });

test('parseQueryLog skips blank and counts invalid', () => {
	const text = '{"t":0.1,"kind":"query","sql":"select 1"}\n\n{"t":0.2,"kind":"execute","sql":"x"}\n{oops\n[1]\n{"t":0.3,"kind":"query"}\n';
	const { entries, invalid } = parseQueryLog(text);
	expect(entries).toHaveLength(3);
	expect(invalid).toBe(2);
	expect(parseQueryLog('')).toEqual({ entries: [], invalid: 0 });
});

test('filterQueryLog by kind, decision, text, errors', () => {
	const all = [
		e({ kind: 'execute', sql: 'select 1', decision: 'allow' }),
		e({ kind: 'query', sql: 'DROP TABLE t', decision: 'deny', error: 'denied' }),
		e({ kind: 'command', command: 'ls' })
	];
	expect(filterQueryLog(all, { kind: 'execute' })).toHaveLength(1);
	expect(filterQueryLog(all, { decision: 'allow' })).toHaveLength(1);
	expect(filterQueryLog(all, { text: 'SELECT' })).toHaveLength(1);
	expect(filterQueryLog(all, { text: 'ls' })).toHaveLength(1);
	expect(filterQueryLog(all, { errorsOnly: true })).toHaveLength(1);
	expect(filterQueryLog(all, {})).toHaveLength(3);
});

test('queryLogPage shows the first 1000 and the rest on demand', () => {
	const all = Array.from({ length: 1500 }, () => e({}));
	expect(queryLogPage(all, 1000)).toMatchObject({ rest: 500 });
	expect(queryLogPage(all, 1000).visible).toHaveLength(1000);
	expect(queryLogPage(all, 2000)).toMatchObject({ rest: 0 });
});

test('verifiedBanner maps the header to a banner tone', () => {
	expect(verifiedBanner('true')).toBe('success');
	expect(verifiedBanner('false')).toBe('alert');
	expect(verifiedBanner(null)).toBeUndefined();
});

test('distinct lists sorted non-empty values', () => {
	expect(distinct([e({ kind: 'b' }), e({ kind: 'a' }), e({ kind: 'b', decision: 'allow' })], 'kind')).toEqual(['a', 'b']);
	expect(distinct([e({}), e({ decision: 'allow' })], 'decision')).toEqual(['allow']);
});

test('fileColumns splits a file line into op, paths, bytes and a sha256 prefix', () => {
	const sha256 = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef';
	expect(fileColumns(e({ kind: 'file', command: 'rename /a -> /b', bytes: 5, sha256, decision: 'allow' }))).toEqual({
		op: 'rename',
		paths: '/a -> /b',
		bytes: '5',
		sha256: '0123456789ab'
	});
	expect(fileColumns(e({ kind: 'file', command: 'realpath' }))).toEqual({ op: 'realpath', paths: '', bytes: '', sha256: '' });
});

test('decisionTone colors allow, approval and deny', () => {
	expect(decisionTone('allow')).toBe('accent');
	expect(decisionTone('approval')).toBe('upcoming');
	expect(decisionTone('deny')).toBe('alert');
	expect(decisionTone(undefined)).toBe('ghost');
	expect(decisionTone('constructor')).toBe('ghost');
});

test('httpColumns shows method, status, path and the frames of a WebSocket', () => {
	const line = e({ kind: 'request', command: 'GET /api/health', method: 'GET', path: '/api/health', status: 200, frames_in: 3, frames_out: 2 });
	expect(httpColumns(line)).toEqual({ method: 'GET', status: '200', path: '/api/health', frames: '3 / 2' });
	expect(httpColumns(e({ kind: 'request', command: 'GET /', method: 'GET', path: '/', status: 204 }))).toEqual({ method: 'GET', status: '204', path: '/', frames: '' });
	expect(filterQueryLog([line, e({ sql: 'select 1' })], { text: 'health' })).toEqual([line]);
});

test('httpDetails lists the masked query and the logged body of a request line, only when present', () => {
	expect(httpDetails(e({ kind: 'request', method: 'POST', path: '/api', query: 'a=*&b=*', body: '{"x":1}' }))).toEqual([
		{ key: 'query', text: 'a=*&b=*' },
		{ key: 'body', text: '{"x":1}' }
	]);
	expect(httpDetails(e({ kind: 'request', method: 'GET', path: '/' }))).toEqual([]);
});

test('httpDetails shows whom a request acted as and the approval it went out on', () => {
	const line = '{"t":1,"kind":"stream_start","command":"GET /api/v1/pods","method":"GET","impersonated":{"user":"werbot:alice","uid":"u-1","groups":["devs","ops"]},"approval":"a-1"}';
	const [entry] = parseQueryLog(line).entries;
	expect(httpDetails(entry)).toEqual([
		{ key: 'user', text: 'werbot:alice' },
		{ key: 'uid', text: 'u-1' },
		{ key: 'groups', text: 'devs, ops' },
		{ key: 'approval', text: 'a-1' }
	]);
	expect(httpDetails(e({ impersonated: { user: 'werbot:alice' } }))).toEqual([{ key: 'user', text: 'werbot:alice' }]);
});
