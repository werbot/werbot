import type { MessageInitShape } from '@bufbuild/protobuf';
import { durationFromMs, timestampMs } from '@bufbuild/protobuf/wkt';
import type { AuditSink, AuditSinkKind, AuditSinkServiceCreateRequestSchema } from '#lib/gen/werbot/v1/audit_pb.js';
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';
import { formatDuration } from '#lib/duration.js';
import { auditSinkFields } from '#lib/ext/audit-sinks.js';
import { buildConfigJSON, shown, type AuditSinkField } from './fields.js';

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
	/** a module kind without fields: its config as JSON text */
	configJson: string;
	/** a module kind with fields (#lib/ext/audit-sinks): their values */
	values: Record<string, unknown>;
}

type SinkInput = Exclude<MessageInitShape<typeof AuditSinkServiceCreateRequestSchema>, { $typeName: string }>;

const FAILING_AFTER_MS = 3_600_000;

/** webhook, syslog and otlp have the core config; any other kind is a module kind with config_json. */
const CORE_KINDS = ['webhook', 'syslog', 'otlp'];
export const isCore = (kind: string) => CORE_KINDS.includes(kind);

/** The formats a kind of ListSinkKinds takes (cef only syslog); none for a kind not registered. */
export function formatsFor(kinds: AuditSinkKind[], kind: string): string[] {
	return kinds.find((k) => k.kind === kind)?.formats ?? [];
}

/** The kinds a sink may be created with: a module kind needs its feature in a license that has not expired. */
export function offeredKinds(kinds: AuditSinkKind[], f: Pick<GetFeaturesResponse, 'features' | 'status'>): AuditSinkKind[] {
	// the menu order: the core kinds as before the registry, then the module kinds by name
	const rank = (k: AuditSinkKind) => (isCore(k.kind) ? CORE_KINDS.indexOf(k.kind) : CORE_KINDS.length);
	return kinds
		.filter((k) => !k.feature || (f.status !== 'expired' && f.features.includes(k.feature)))
		.sort((a, b) => rank(a) - rank(b) || a.kind.localeCompare(b.kind));
}

/** A module sink whose kind is not offered (gone, unlicensed or expired): its settings are read-only. */
export function locked(kind: string, kinds: AuditSinkKind[], f: Pick<GetFeaturesResponse, 'features' | 'status'>): boolean {
	return !isCore(kind) && !offeredKinds(kinds, f).some((k) => k.kind === kind);
}

/** An enabled module sink whose license has expired: it can still be disabled (the server takes only that Update) or deleted. */
export function canDisable(s: AuditSink, kinds: AuditSinkKind[], f: Pick<GetFeaturesResponse, 'features' | 'status'>): boolean {
	const feature = kinds.find((k) => k.kind === s.kind)?.feature;
	return s.enabled && !isCore(s.kind) && f.status === 'expired' && !!feature && f.features.includes(feature);
}

/** The Update that only disables s: every other field as listed, no secret. */
export function disableInput(s: AuditSink) {
	const { id, name, kind, format, categories, config, configJson } = s;
	return { sink: { id, name, kind, format, categories, config, configJson, enabled: false }, secret: '' };
}

const defaults = (fields: AuditSinkField[] = []) => Object.fromEntries(fields.filter((f) => f.default !== undefined).map((f) => [f.key, f.default]));

/** d on another kind: a format the kind does not take falls back to its first; module fields start at their defaults. */
export function withKind(d: SinkDraft, kind: string, kinds: AuditSinkKind[]): SinkDraft {
	const formats = formatsFor(kinds, kind);
	return { ...d, kind, format: formats.includes(d.format) ? d.format : (formats[0] ?? ''), configJson: '', values: defaults(auditSinkFields[kind]) };
}

function parseObject(text: string): Record<string, unknown> {
	try {
		const v: unknown = JSON.parse(text);
		return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : {};
	} catch {
		return {};
	}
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
		enabled: s?.enabled ?? true,
		configJson: s?.configJson ?? '',
		values: parseObject(s?.configJson || '{}')
	};
}

/** The create or update input: enabled is always sent (a missing one stores a disabled sink). */
export function fromDraft(d: SinkDraft): SinkInput & { sink: NonNullable<SinkInput['sink']> } {
	const syslog = d.kind === 'syslog';
	const sink = { name: d.name.trim(), kind: d.kind, format: d.format, categories: d.categories, enabled: d.enabled };
	if (!isCore(d.kind)) {
		const fields = auditSinkFields[d.kind];
		// a secret field the values hide (when) sends no secret
		const hidden = !!fields?.some((f) => f.secret) && !shown(fields, d.values).some((f) => f.secret);
		// config stays required by the API: a module kind sends it empty
		return {
			sink: { ...sink, config: {}, configJson: fields ? buildConfigJSON(fields, d.values, parseObject(d.configJson || '{}')) : d.configJson.trim() },
			secret: hidden ? '' : d.secret.trim()
		};
	}
	return {
		sink: {
			...sink,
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
