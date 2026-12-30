import type { JsonObject } from '@bufbuild/protobuf';
import { m } from '#lib/paraglide/messages.js';

/** The data of an audit event in one line, keys in order: the wire order of a map changes between loads. */
export function eventDetails(data?: JsonObject): string {
	return Object.entries(data ?? {})
		.sort(([a], [b]) => a.localeCompare(b))
		.map(([k, v]) => `${k}: ${typeof v === 'string' ? v : JSON.stringify(v)}`)
		.join(' · ');
}

/** The MSP that an event about its access or its quotas names; '' for every other event. */
export const eventMSP = (data?: JsonObject): string => (typeof data?.msp_parent_org_name === 'string' ? data.msp_parent_org_name : '');

// the names of event data that hold a command, a query or arguments (internal/audit/support.go textKeys)
const textKey = /command|query|sql|statement|argument|explanation|(^|_)script|^text$|^target$/i;

/** The data of an event as JSON; a text that the server emptied for support (text_hidden) says so. */
export function eventData(data: JsonObject = {}): string {
	const hidden = data.text_hidden === true;
	return JSON.stringify(data, (k, v) => (hidden && v === '' && textKey.test(k) ? m.support_hidden_text() : v), 2);
}
