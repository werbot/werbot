// The exports of the data of an organization: what the list says about each, and
// when the next one is possible. An export that lacks recordings is never called
// ready or complete.
import { Code, ConnectError } from '@connectrpc/connect';
import { timestampFromMs, timestampMs, type Timestamp } from '@bufbuild/protobuf/wkt';
import type { BadgeTone } from '#lib/ui/index.js';
import type { OrgExport } from '#lib/gen/werbot/v1/organization_pb.js';
import { fmt, fmtShort } from '#lib/format.js';
import { m } from '#lib/paraglide/messages.js';

/** The time from the start of an export that did not fail to the next one, as the server has it. */
const EVERY_MS = 24 * 3_600_000;
/** The same after one that filled the disk of the server. */
const AFTER_DISK_FULL_MS = 3_600_000;

/** The address of the archive; '' unless the export is ready. */
export const exportLink = (x: OrgExport) => (x.status === 'ready' ? x.downloadUrl : '');

export const isRunning = (x: OrgExport) => x.status === 'pending' || x.status === 'running';

/** When the next export is possible, to the second as the server says it; undefined: at now. The newest export is the first of list. */
export function nextExport(list: OrgExport[], now: number): Timestamp | undefined {
	const after = (x: OrgExport | undefined, pause: number) => (x?.createdAt ? timestampMs(x.createdAt) + pause : 0);
	const last = Math.max(after(list.find((x) => x.status !== 'failed'), EVERY_MS), after(list.find((x) => x.failureCode === 'disk_full'), AFTER_DISK_FULL_MS));
	const next = (Math.floor(last / 1000) + 1) * 1000;
	return next > now ? timestampFromMs(next) : undefined;
}

/** What the server says to a second start: another export runs, or the day is not over. '' for any other error, since these two are none. */
export function startRefused(e: unknown): string {
	const { code, rawMessage } = ConnectError.from(e);
	if (code === Code.FailedPrecondition && rawMessage.startsWith('an export of the organization is not finished yet')) return m.orgdata_export_one_at_a_time();
	const at = code === Code.ResourceExhausted ? /^next export possible at (\S+): /.exec(rawMessage) : null;
	const ms = at ? Date.parse(at[1]) : NaN;
	return Number.isNaN(ms) ? '' : m.orgdata_export_next({ time: fmt(timestampFromMs(ms)) });
}

const failures: Record<string, () => string> = {
	too_slow: m.orgdata_export_failed_too_slow,
	timeout: m.orgdata_export_failed_timeout,
	too_large: m.orgdata_export_failed_too_large,
	disk_full: m.orgdata_export_failed_disk_full,
	key_lost: m.orgdata_export_failed_key_lost,
	interrupted: m.orgdata_export_failed_interrupted,
	failed: m.orgdata_export_failed_other
};

/** Why an export failed and what to do. Any other code is mostly one of the storage and shows as it is. refusedUntil comes from the server only: the list does not show what else needs a lost key. */
export function failureText(code: string, refusedUntil?: Timestamp): string {
	if (code === 'key_lost' && refusedUntil) return m.orgdata_export_failed_key_lost_until({ time: fmt(refusedUntil) });
	return Object.hasOwn(failures, code) ? failures[code]() : m.orgdata_export_failed_code({ code });
}

// which export came in the place of x; the list holds the newest 100 only
function replacedBy(x: OrgExport, list: OrgExport[]): string {
	const newer = list.find((o) => o.id === x.replacedBy);
	return newer ? m.orgdata_export_replaced_by({ time: fmtShort(newer.createdAt) }) : m.orgdata_export_replaced_by_newer();
}

/** The badge of an export and the line under it. list has the export that replaced it. */
export function exportStatus(x: OrgExport, list: OrgExport[] = []): { tone: BadgeTone; label: string; detail: string } {
	const missing = x.skippedRecordings > 0 ? m.orgdata_export_missing({ count: String(x.skippedRecordings) }) : '';
	switch (x.status) {
		case 'pending':
			return { tone: 'upcoming', label: m.orgdata_export_pending(), detail: m.orgdata_export_wait() };
		case 'running':
			return { tone: 'upcoming', label: m.orgdata_export_running(), detail: m.orgdata_export_wait() };
		case 'failed':
			return { tone: 'alert', label: m.orgdata_export_failed(), detail: failureText(x.failureCode, x.refusedUntil) };
		case 'ready':
			if (missing) return { tone: 'alert', label: m.orgdata_export_incomplete(), detail: missing };
			return { tone: 'accent', label: m.orgdata_export_ready(), detail: '' };
		case 'expired':
			if (x.replacedBy) {
				const label = missing ? m.orgdata_export_replaced_incomplete() : m.orgdata_export_replaced();
				return { tone: 'ghost', label, detail: `${replacedBy(x, list)} ${missing}`.trim() };
			}
			return { tone: 'ghost', label: missing ? m.orgdata_export_expired_incomplete() : m.orgdata_export_expired(), detail: missing };
	}
	return { tone: 'ghost', label: x.status, detail: missing };
}
