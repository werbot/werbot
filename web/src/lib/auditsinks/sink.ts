import type { MessageInitShape } from '@bufbuild/protobuf';
import { durationFromMs, timestampMs } from '@bufbuild/protobuf/wkt';
import type { AuditSink, AuditSinkServiceCreateRequestSchema } from '#lib/gen/werbot/v1/audit_pb.js';
import { formatDuration } from '#lib/duration.js';

export const KINDS = ['webhook', 'syslog', 'otlp'] as const;
export const CATEGORIES = ['audit', 'sessions', 'queries', 'tool_calls'] as const;

/** The sink form: secret is write only (empty keeps the stored one, or generates a webhook secret on create). */
export interface SinkDraft {
	name: string;
	kind: string;
	format: string;
	categories: string[];
	/** webhook and otlp */
	url: string;
	/** syslog: host[:port], with tls and maxOctets */
	address: string;
	tls: boolean;
	caPem: string;
	/** empty: 8192 */
	maxOctets: string;
	secret: string;
	enabled: boolean;
}

type SinkInput = Exclude<MessageInitShape<typeof AuditSinkServiceCreateRequestSchema>, { $typeName: string }>;

const FAILING_AFTER_MS = 3_600_000;

/** cef is a syslog format only (the server refuses it elsewhere). */
export function formatsFor(kind: string): string[] {
	return kind === 'syslog' ? ['ocsf', 'native', 'cef'] : ['ocsf', 'native'];
}

/** d on another kind; a format the kind does not offer falls back to ocsf. */
export function withKind(d: SinkDraft, kind: string): SinkDraft {
	return { ...d, kind, format: formatsFor(kind).includes(d.format) ? d.format : 'ocsf' };
}

/** empty (8192) or a whole number from 2048 to 65536, as the API rule. */
export function maxOctetsValid(v: string): boolean {
	const text = v.trim();
	if (!text) return true;
	const n = /^\d+$/.test(text) ? Number(text) : 0;
	return n >= 2048 && n <= 65536;
}

export function toDraft(s?: AuditSink): SinkDraft {
	const c = s?.config;
	return {
		name: s?.name ?? '',
		kind: s?.kind ?? 'webhook',
		format: s?.format ?? 'ocsf',
		categories: s ? [...s.categories] : ['audit', 'sessions'],
		url: c?.url ?? '',
		address: c?.address ?? '',
		tls: c?.tls ?? true,
		caPem: c?.caPem ?? '',
		maxOctets: c?.maxOctets ? String(c.maxOctets) : '',
		secret: '',
		enabled: s?.enabled ?? true
	};
}

/** The create or update input: enabled is always sent (a missing one stores a disabled sink). */
export function fromDraft(d: SinkDraft): SinkInput & { sink: NonNullable<SinkInput['sink']> } {
	const syslog = d.kind === 'syslog';
	return {
		sink: {
			name: d.name.trim(),
			kind: d.kind,
			format: d.format,
			categories: d.categories,
			enabled: d.enabled,
			config: {
				url: syslog ? '' : d.url.trim(),
				address: syslog ? d.address.trim() : '',
				tls: syslog && d.tls,
				caPem: d.caPem.trim(),
				maxOctets: syslog ? Number(d.maxOctets.trim()) || 0 : 0
			}
		},
		secret: d.secret.trim()
	};
}

/** An enabled sink that has not delivered for more than an hour: the dashboard and the page show a banner. */
export function failingLong(s: AuditSink, now = new Date()): boolean {
	return s.enabled && !!s.failingSince && now.getTime() - timestampMs(s.failingSince) > FAILING_AFTER_MS;
}

/** Time since the last success (else since creation), as "1h5m". */
export function lagText(s: AuditSink): string {
	return formatDuration(durationFromMs(Number(s.lagSeconds) * 1000));
}

/** Names of the sinks failing for more than an hour. */
export function failingNames(sinks: AuditSink[], now = new Date()): string[] {
	return sinks.filter((s) => failingLong(s, now)).map((s) => s.name);
}

/** d as a datetime-local value in the browser's time zone ("2026-11-30T12:05"). */
export function localDateTime(d: Date): string {
	const p = (n: number) => String(n).padStart(2, '0');
	return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}
