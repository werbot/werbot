import type { JsonObject } from '@bufbuild/protobuf';

/** The data of an audit event in one line, keys in order: the wire order of a map changes between loads. */
export function eventDetails(data?: JsonObject): string {
	return Object.entries(data ?? {})
		.sort(([a], [b]) => a.localeCompare(b))
		.map(([k, v]) => `${k}: ${typeof v === 'string' ? v : JSON.stringify(v)}`)
		.join(' · ');
}
