// The form fields of module audit sink kinds: the field type of the
// extension point #lib/ext/audit-sinks and the config_json they build.

/** One field of a module sink kind's form. */
export type AuditSinkField = {
	/** the config_json key */
	key: string;
	label: () => string;
	type: 'text' | 'select' | 'switch' | 'textarea' | 'tags' | 'hint';
	/** select values */
	options?: string[];
	/** the value of a new sink */
	default?: unknown;
	/** the request's write-only secret, never in config_json */
	secret?: boolean;
	/** a hint field's text for the sink (empty id for a new sink) */
	hint?: (sinkId: string) => string;
	/** shown only while it answers true for the form's values; a hidden secret is not sent */
	when?: (values: Record<string, unknown>) => boolean;
	/** a short field: two half fields in a row share it, as the core drawer pairs Kind and Format */
	half?: boolean;
};

/** The fields the form shows for values: those without when, or whose when answers true. */
export const shown = (fields: AuditSinkField[], values: Record<string, unknown>) => fields.filter((f) => !f.when || f.when(values));

/** The form rows of fields: two consecutive half fields share a row; any other field has a row of its own. */
export function rows(fields: AuditSinkField[]): AuditSinkField[][] {
	const out: AuditSinkField[][] = [];
	for (const f of fields) {
		const last = out.at(-1);
		if (f.half && last?.length === 1 && last[0].half) last.push(f);
		else out.push([f]);
	}
	return out;
}

const empty = (v: unknown) => v === undefined || v === null || (typeof v === 'string' && v.trim() === '') || (Array.isArray(v) && v.length === 0);

// typed is v in the JSON type of like (the stored value or the field default): the form edits text as strings.
function typed(v: unknown, like: unknown): unknown {
	if (typeof v !== 'string') return v;
	const text = v.trim();
	if (typeof like === 'number' && text !== '' && Number.isFinite(Number(text))) return Number(text);
	if (typeof like === 'boolean' && (text === 'true' || text === 'false')) return text === 'true';
	return text;
}

/**
 * The config_json of values by fields over the stored config: keys the fields do not
 * name and the key order stay as stored, so an unchanged config round-trips (a changed
 * config needs the secret again). No secret or hint field, no empty value; a value
 * keeps the JSON type of its stored value or default.
 */
export function buildConfigJSON(fields: AuditSinkField[], values: Record<string, unknown>, stored: Record<string, unknown> = {}): string {
	const out: Record<string, unknown> = { ...stored };
	for (const f of fields) {
		if (f.secret || f.type === 'hint') continue;
		const raw = values[f.key];
		// the form keeps tags as the comma-separated text being typed
		const v = f.type === 'tags' && typeof raw === 'string' ? raw.split(',').map((t) => t.trim()).filter(Boolean) : raw;
		if (empty(v)) delete out[f.key];
		else out[f.key] = typed(v, stored[f.key] ?? f.default);
	}
	return JSON.stringify(out);
}
