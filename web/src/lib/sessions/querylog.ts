import type { BadgeTone, BannerTone } from '#lib/ui/index.js';

/** One `.querylog` line (see docs/databases.md, docs/sftp.md); the text is `sql`, or `command` for command, request, tool_call and file kinds. */
export type QueryLogEntry = {
	t: number;
	kind: string;
	sql?: string;
	command?: string;
	db?: string;
	params?: string[];
	statement?: string;
	classes?: string[];
	tables?: string[];
	decision?: string;
	policy_ids?: string[];
	rows?: number;
	bytes?: number;
	duration_us?: number;
	error?: string;
	sha256?: string;
	// an http request line of a site session (the text is `command`: "<METHOD> <path>")
	method?: string;
	host?: string;
	path?: string;
	query?: string;
	status?: number;
	req_bytes?: number;
	resp_bytes?: number;
	frames_in?: number;
	frames_out?: number;
	body?: string;
	// whom a kubernetes request acted as, and the approval a request went out on
	impersonated?: { user: string; uid?: string; groups?: string[] };
	approval?: string;
};

export type QueryLogFilter = { kind?: string; decision?: string; text?: string; errorsOnly?: boolean };

/** Rows shown before "show more". */
export const QUERYLOG_PAGE = 1000;

/** NDJSON to entries; blank lines are skipped, a line that is not a JSON object with a kind counts as invalid. */
export function parseQueryLog(text: string): { entries: QueryLogEntry[]; invalid: number } {
	const entries: QueryLogEntry[] = [];
	let invalid = 0;
	for (const line of text.split('\n')) {
		if (!line.trim()) continue;
		try {
			const v = JSON.parse(line);
			if (v && typeof v === 'object' && !Array.isArray(v) && typeof v.kind === 'string') entries.push(v);
			else invalid++;
		} catch {
			invalid++;
		}
	}
	return { entries, invalid };
}

export const entryText = (e: QueryLogEntry) => e.sql ?? e.command ?? '';

/** The columns of a file line: the op (first word of its command), its paths (the rest), bytes and the first 12 hex digits of sha256; absent values are empty. */
export function fileColumns(e: QueryLogEntry): { op: string; paths: string; bytes: string; sha256: string } {
	const text = entryText(e);
	const at = text.indexOf(' ');
	return {
		op: at < 0 ? text : text.slice(0, at),
		paths: at < 0 ? '' : text.slice(at + 1),
		bytes: String(e.bytes ?? ''),
		sha256: e.sha256?.slice(0, 12) ?? ''
	};
}

/** The columns of an http request line: method, status, path and, for a WebSocket, the frames in / out; absent values are empty. */
export function httpColumns(e: QueryLogEntry): { method: string; status: string; path: string; frames: string } {
	return {
		method: e.method ?? '',
		status: String(e.status ?? ''),
		path: e.path ?? '',
		frames: e.frames_in === undefined && e.frames_out === undefined ? '' : `${e.frames_in ?? 0} / ${e.frames_out ?? 0}`
	};
}

/** The detail rows of an http request line shown when it is opened: the query (values already masked by the gateway), the logged body,
 * whom it acted as and its approval; absent ones are left out. */
export function httpDetails(e: QueryLogEntry): { key: 'query' | 'body' | 'user' | 'uid' | 'groups' | 'approval'; text: string }[] {
	return [
		{ key: 'query' as const, text: e.query ?? '' },
		{ key: 'body' as const, text: e.body ?? '' },
		{ key: 'user' as const, text: e.impersonated?.user ?? '' },
		{ key: 'uid' as const, text: e.impersonated?.uid ?? '' },
		{ key: 'groups' as const, text: e.impersonated?.groups?.join(', ') ?? '' },
		{ key: 'approval' as const, text: e.approval ?? '' }
	].filter((d) => d.text);
}

const decisionTones: Record<string, BadgeTone> = { allow: 'accent', approval: 'upcoming', deny: 'alert' };

/** The badge tone of a decision; an unknown or absent one is ghost. */
export const decisionTone = (d?: string): BadgeTone =>
	d && Object.hasOwn(decisionTones, d) ? decisionTones[d] : 'ghost';

/** Keeps entries matching every set filter; the text matches the sql or command without case. */
export function filterQueryLog(entries: QueryLogEntry[], f: QueryLogFilter): QueryLogEntry[] {
	const text = f.text?.trim().toLowerCase();
	return entries.filter(
		(e) =>
			(!f.kind || e.kind === f.kind) &&
			(!f.decision || e.decision === f.decision) &&
			(!f.errorsOnly || !!e.error) &&
			(!text || entryText(e).toLowerCase().includes(text))
	);
}

/** The first `shown` entries and how many are left behind. */
export function queryLogPage(entries: QueryLogEntry[], shown: number): { visible: QueryLogEntry[]; rest: number } {
	return { visible: entries.slice(0, shown), rest: Math.max(0, entries.length - shown) };
}

/** The integrity banner for the X-Werbot-Recording-Verified header; none when the header is absent. */
export function verifiedBanner(header: string | null): BannerTone | undefined {
	if (header === 'true') return 'success';
	if (header === 'false') return 'alert';
	return undefined;
}

/** The distinct non-empty values of a field, sorted; they fill the filter menus. */
export const distinct = (entries: QueryLogEntry[], key: 'kind' | 'decision') => [...new Set(entries.map((e) => e[key]).filter((v): v is string => !!v))].sort();
