// The exports of the data of an organization: what the list says about each, and
// when the next one is possible. An export that lacks recordings is never called
// ready or complete.
import { Code, ConnectError } from '@connectrpc/connect';
import { timestampFromMs, timestampMs, type Timestamp } from '@bufbuild/protobuf/wkt';
import type { BadgeTone } from '#lib/ui/index.js';
import type { OrgExport } from '#lib/gen/werbot/v1/organization_pb.js';
import { m } from '#lib/paraglide/messages.js';

/** The time from the start of an export that did not fail to the next one, as the server has it. */
const EVERY_MS = 24 * 3_600_000;

/** The address of the archive; '' unless the export is ready. */
export const exportLink = (x: OrgExport) => (x.status === 'ready' ? x.downloadUrl : '');

export const isRunning = (x: OrgExport) => x.status === 'pending' || x.status === 'running';

/** When the next export is possible, to the second as the server says it; undefined: at now. The newest export is the first of list. */
export function nextExport(list: OrgExport[], now: number): Timestamp | undefined {
	const last = list.find((x) => x.status !== 'failed');
	if (!last?.createdAt) return undefined;
	const next = (Math.floor((timestampMs(last.createdAt) + EVERY_MS) / 1000) + 1) * 1000;
	return next > now ? timestampFromMs(next) : undefined;
}

/** The time in the refusal of a second export within a day; undefined for any other error. */
export function refusedUntil(e: unknown): Timestamp | undefined {
	const c = ConnectError.from(e);
	const at = c.code === Code.ResourceExhausted ? /^next export possible at (\S+): /.exec(c.rawMessage) : null;
	const ms = at ? Date.parse(at[1]) : NaN;
	return Number.isNaN(ms) ? undefined : timestampFromMs(ms);
}

const failures: Record<string, () => string> = {
	too_slow: m.orgdata_export_failed_too_slow,
	timeout: m.orgdata_export_failed_timeout,
	too_large: m.orgdata_export_failed_too_large,
	key_lost: m.orgdata_export_failed_key_lost,
	interrupted: m.orgdata_export_failed_interrupted,
	failed: m.orgdata_export_failed_other
};

/** Why an export failed and what to do. Any other code is mostly one of the storage and shows as it is. */
export const failureText = (code: string) => (Object.hasOwn(failures, code) ? failures[code]() : m.orgdata_export_failed_code({ code }));

/** The badge of an export and the line under it. */
export function exportStatus(x: OrgExport): { tone: BadgeTone; label: string; detail: string } {
	const missing = x.skippedRecordings > 0 ? m.orgdata_export_missing({ count: String(x.skippedRecordings) }) : '';
	switch (x.status) {
		case 'pending':
			return { tone: 'upcoming', label: m.orgdata_export_pending(), detail: m.orgdata_export_wait() };
		case 'running':
			return { tone: 'upcoming', label: m.orgdata_export_running(), detail: m.orgdata_export_wait() };
		case 'failed':
			return { tone: 'alert', label: m.orgdata_export_failed(), detail: failureText(x.failureCode) };
		case 'ready':
			if (missing) return { tone: 'alert', label: m.orgdata_export_incomplete(), detail: missing };
			return { tone: 'accent', label: m.orgdata_export_ready(), detail: '' };
		case 'expired':
			return { tone: 'ghost', label: missing ? m.orgdata_export_expired_incomplete() : m.orgdata_export_expired(), detail: missing };
	}
	return { tone: 'ghost', label: x.status, detail: missing };
}
