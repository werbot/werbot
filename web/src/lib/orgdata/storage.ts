// The own recording bucket of an organization: the form draft, what a change
// of it does, and the text of a refused save. The secret access key is write
// only: no draft starts with one.
import { Code, ConnectError } from '@connectrpc/connect';
import { serverText } from '#lib/errors.js';
import type { OrgStorage } from '#lib/gen/werbot/v1/organization_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { m } from '#lib/paraglide/messages.js';

export type StorageDraft = Record<'endpoint' | 'bucket' | 'prefix' | 'region' | 'accessKey' | 'secretAccessKey', string>;
export type StorageField = keyof StorageDraft;

export function toDraft(s?: OrgStorage): StorageDraft {
	return { endpoint: s?.endpoint ?? '', bucket: s?.bucket ?? '', prefix: s?.prefix ?? '', region: s?.region ?? '', accessKey: s?.accessKey ?? '', secretAccessKey: '' };
}

/** The request of a draft: no setting and no key has a space at an end, a pasted one is cut off. */
export function toRequest(d: StorageDraft): StorageDraft {
	return { endpoint: d.endpoint.trim(), bucket: d.bucket.trim(), prefix: d.prefix.trim(), region: d.region.trim(), accessKey: d.accessKey.trim(), secretAccessKey: d.secretAccessKey.trim() };
}

// the server saves an address in lower case, without port 443 and a slash at its end. The long and the
// IPv4-mapped spelling of an IPv6 address still differ here: the page then asks although nothing moves
const address = (raw: string) => raw.toLowerCase().replace(/\/$/, '').replace(/:443$/, '');

function differs(s: OrgStorage, d: StorageDraft, keys: Array<'endpoint' | 'bucket' | 'prefix' | 'accessKey'>): boolean {
	const req = toRequest(d);
	req.endpoint = address(req.endpoint);
	return keys.some((k) => req[k] !== s[k]);
}

/** Whether saving d puts the recordings of s out of reach. */
export const movesObjects = (s: OrgStorage, d: StorageDraft) => differs(s, d, ['endpoint', 'bucket', 'prefix']);

/** The stored secret is never sent to another endpoint, bucket or access key. */
export const needsSecret = (s: OrgStorage | undefined, d: StorageDraft) => !s || differs(s, d, ['endpoint', 'bucket', 'accessKey']);

/** The warning of a change or removal that leaves `left` recordings behind; '' without one. */
export const unreadableWarning = (left: bigint) => (left > 0n ? m.orgdata_unreadable_warning({ count: String(left) }) : '');

/** The server counts the recordings of the bucket that is set; without one, those of every own bucket. */
export function recordingsNote(s: OrgStorage | undefined, left: bigint): string {
	if (left === 0n) return '';
	return (s ? m.orgdata_recordings_here : m.orgdata_recordings_left)({ count: String(left) });
}

export const canChange = (role: Role) => role === Role.OWNER;

const fields: Record<string, StorageField> = {
	endpoint: 'endpoint',
	bucket: 'bucket',
	prefix: 'prefix',
	region: 'region',
	access_key: 'accessKey',
	secret_access_key: 'secretAccessKey'
};
const operations: Record<string, () => string> = { put: m.orgdata_check_put, get: m.orgdata_check_get, delete: m.orgdata_check_delete, list: m.orgdata_check_list };

/**
 * What a refused save says: the text of one field, or of a failed check of the
 * bucket (no field); null for any other error.
 */
export function saveProblem(e: unknown): { field?: StorageField; text: string } | null {
	const c = ConnectError.from(e);
	const reason = c.code === Code.InvalidArgument ? String(serverText(c)) : '';
	const check = /^storage check failed: (put|get|delete|list): (.+)$/.exec(reason);
	if (check) return { text: m.orgdata_check_failed({ operation: operations[check[1]](), code: check[2] }) };
	const [, name, text] = /^(\w+): (.+)$/.exec(reason) ?? [];
	// the server refuses many spellings of an address with one short text
	if (name === 'endpoint') return { field: name, text: m.orgdata_endpoint_refused() };
	return Object.hasOwn(fields, name ?? '') ? { field: fields[name], text: text[0].toUpperCase() + text.slice(1) } : null;
}
