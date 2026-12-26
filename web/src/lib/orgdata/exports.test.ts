import { Code, ConnectError } from '@connectrpc/connect';
import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampDate, timestampFromDate } from '@bufbuild/protobuf/wkt';
import { expect, test } from 'vitest';
import { OrgExportSchema } from '#lib/gen/werbot/v1/organization_pb.js';
import { fmt, fmtShort } from '#lib/format.js';
import { exportLink, exportStatus, failureText, nextExport, startRefused } from './exports';

const make = (x: MessageInitShape<typeof OrgExportSchema>) => create(OrgExportSchema, x);
const at = (iso: string) => timestampFromDate(new Date(iso));
const statuses = ['pending', 'running', 'ready', 'failed', 'expired'];

test('only a ready export has a link', () => {
	const linked = statuses.filter((status) => exportLink(make({ status, downloadUrl: '/api/exports/1' })));
	expect(linked).toEqual(['ready']);
	expect(exportLink(make({ status: 'ready', downloadUrl: '/api/exports/1' }))).toBe('/api/exports/1');
});

test('the next export is possible a day after the newest one that did not fail', () => {
	const now = Date.parse('2026-12-22T12:00:00Z');
	const next = (...list: [string, string][]) => {
		const t = nextExport(list.map(([status, created]) => make({ status, createdAt: at(created) })), now);
		return t && timestampDate(t).toISOString();
	};
	expect(next()).toBeUndefined();
	// the server says the second after it, too
	for (const status of ['pending', 'running', 'ready', 'expired']) expect(next([status, '2026-12-22T10:00:00.400Z']), status).toBe('2026-12-23T10:00:01.000Z');
	expect(next(['failed', '2026-12-22T11:00:00Z'])).toBeUndefined();
	expect(next(['failed', '2026-12-22T11:00:00Z'], ['ready', '2026-12-21T13:00:00Z'], ['expired', '2026-12-10T13:00:00Z'])).toBe('2026-12-22T13:00:01.000Z');
	expect(next(['ready', '2026-12-21T12:00:00Z'])).toBe('2026-12-22T12:00:01.000Z');
	expect(next(['ready', '2026-12-21T11:59:59Z'])).toBeUndefined();
});

test('after an export that filled the disk the next one is possible in an hour', () => {
	const now = Date.parse('2026-12-22T12:00:00Z');
	const failed = (created: string, failureCode = 'disk_full') => make({ status: 'failed', failureCode, createdAt: at(created) });
	const next = (...list: ReturnType<typeof make>[]) => {
		const t = nextExport(list, now);
		return t && timestampDate(t).toISOString();
	};
	expect(next(failed('2026-12-22T11:30:00.400Z'))).toBe('2026-12-22T12:30:01.000Z');
	expect(next(failed('2026-12-22T11:50:00Z', 'AccessDenied'), failed('2026-12-22T11:30:00Z'))).toBe('2026-12-22T12:30:01.000Z');
	expect(next(failed('2026-12-22T10:59:59Z'))).toBeUndefined();
	const ready = make({ status: 'ready', createdAt: at('2026-12-21T12:10:00Z') });
	expect(next(failed('2026-12-22T11:30:00Z'), ready), 'the later of the two').toBe('2026-12-22T12:30:01.000Z');
	expect(next(failed('2026-12-22T11:01:00Z'), ready)).toBe('2026-12-22T12:10:01.000Z');
});

test('the refusal of a second start says why, and no other error counts as one', () => {
	const day = 'next export possible at 2026-12-23T10:00:00Z: too many requests';
	const running = 'an export of the organization is not finished yet: failed precondition';
	expect(startRefused(new ConnectError(day, Code.ResourceExhausted))).toBe(`The next export is possible at ${fmt(at('2026-12-23T10:00:00Z'))}.`);
	expect(startRefused(new ConnectError(running, Code.FailedPrecondition))).toMatch(/^An export is not finished yet/);
	for (const [text, code] of [[day, Code.Unavailable], [running, Code.Unavailable], ['too many requests', Code.ResourceExhausted], ['next export possible at noon: too many requests', Code.ResourceExhausted], ['organization suspended: failed precondition', Code.FailedPrecondition]] as const) {
		expect(startRefused(new ConnectError(text, code)), text).toBe('');
	}
});

test('a replaced export says so and by which one, and never looks expired by time', () => {
	const newer = make({ id: 'n', status: 'ready', createdAt: at('2026-12-22T10:00:00Z') });
	const old = make({ id: 'o', status: 'expired', replacedBy: 'n' });
	expect(exportStatus(old, [newer, old])).toEqual({ tone: 'ghost', label: 'Replaced', detail: `Replaced by the export of ${fmtShort(newer.createdAt)}.` });
	expect(exportStatus(old, [old])).toMatchObject({ label: 'Replaced', detail: 'Replaced by a newer export.' });
	const incomplete = exportStatus(make({ status: 'expired', replacedBy: 'n', skippedRecordings: 3 }), [newer]);
	expect(incomplete.label).toBe('Replaced, not complete');
	expect(incomplete.detail).toMatch(/^Replaced by the export of .*not in the archive: 3.*manifest\.json/);
});

test('an export without some recordings is never called ready or complete, and says how many', () => {
	for (const status of [...statuses.filter((s) => s !== 'failed'), 'a later one']) {
		const shown = exportStatus(make({ status, skippedRecordings: 3 }));
		expect(shown.label, status).not.toBe('Ready');
		expect(shown.tone, status).not.toBe('accent');
		if (status === 'pending' || status === 'running') continue; // the number comes with the end
		expect(shown.detail, status).toContain('not in the archive: 3');
		expect(shown.detail, status).toContain('manifest.json');
	}
	expect(exportStatus(make({ status: 'ready', skippedRecordings: 3 }))).toMatchObject({ tone: 'alert', label: 'Not complete' });
	expect(exportStatus(make({ status: 'expired', skippedRecordings: 1 })).label).toBe('Expired, not complete');
});

test('every other status has a word of its own', () => {
	const labels = statuses.map((status) => exportStatus(make({ status })).label);
	expect(labels).toEqual(['Waiting', 'Running', 'Ready', 'Failed', 'Expired']);
	expect(exportStatus(make({ status: 'ready' }))).toEqual({ tone: 'accent', label: 'Ready', detail: '' });
});

test('an export refused for a lost key says until when only if the server does', () => {
	const refusedUntil = at('2026-12-28T10:00:31Z');
	const ready = make({ status: 'ready', expiresAt: at('2026-12-27T10:00:00Z') });
	const dated = exportStatus(make({ status: 'failed', failureCode: 'key_lost', refusedUntil }), [ready]).detail;
	expect(dated).toContain('Ask the operator of this installation to restore it');
	expect(dated).toContain(`no new export is possible until ${fmt(refusedUntil)}`);
	// other causes: a ready export in the list is no reason to guess a date
	const undated = exportStatus(make({ status: 'failed', failureCode: 'key_lost' }), [ready]).detail;
	expect(undated).toMatch(/Ask the operator of this installation to restore it/);
	expect(undated).not.toMatch(/\d|until/);
	expect(exportStatus(make({ status: 'failed', failureCode: 'timeout', refusedUntil })).detail).toBe(failureText('timeout'));
});

test('a failed export says why and what to do', () => {
	const words = { too_slow: '6 hours', timeout: 'did not answer', too_large: 'too much data', disk_full: 'disk of the server is full', key_lost: 'encryption key', interrupted: 'cut off', failed: 'server log' };
	for (const [code, part] of Object.entries(words)) {
		expect(exportStatus(make({ status: 'failed', failureCode: code })).detail, code).toContain(part);
		expect(failureText(code), code).toMatch(/[Aa]sk the operator|Start a new one/);
	}
	// the owner can do something about the size
	expect(failureText('too_large')).toContain('keep recordings for fewer days');
	// a code nobody knows here is shown and blamed on nobody; also a name that every object has
	for (const code of ['AccessDenied', 'http 503', 'dns', 'a_later_word', 'constructor']) {
		expect(failureText(code), code).toContain(`failed with the code ${code}. If it is a code of the storage`);
	}
});
