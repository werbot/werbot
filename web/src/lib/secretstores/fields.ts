import type { MessageInitShape } from '@bufbuild/protobuf';
import type { SecretStore, UpdateSecretStoreRequestSchema } from '#lib/gen/werbot/v1/secret_store_pb.js';

export const METHODS = ['jwt', 'kubernetes', 'approle', 'token'] as const;

export type AuthField = 'role' | 'mount' | 'audience' | 'role_id' | 'auth_secret';

const FIELDS: Record<string, AuthField[]> = {
	jwt: ['role', 'mount', 'audience'],
	kubernetes: ['role', 'mount'],
	approle: ['role_id', 'mount', 'auth_secret'],
	token: ['auth_secret']
};

/** A KV mount row as the form shows it: version "1" or "2". */
export interface MountRow {
	mount: string;
	version: string;
}

/** The store form: name only on create; secret is write only (empty may keep the stored one, see secretRequired). */
export interface StoreDraft {
	name: string;
	address: string;
	namespace: string;
	caPem: string;
	kvMounts: MountRow[];
	method: string;
	/** auth_config values by key: role, mount, audience, role_id */
	config: Record<string, string>;
	secret: string;
	poolIds: string[];
}

/** The create or update input without the name and the id (the name never changes). */
export type StoreInput = Omit<Exclude<MessageInitShape<typeof UpdateSecretStoreRequestSchema>, { $typeName: string }>, 'id'>;

/** The fields the login method shows; an unknown method shows none. */
export function authFields(method: string): AuthField[] {
	return FIELDS[method] ?? [];
}

/** auth_config of the method: only its keys, trimmed, without empty values; the secret is never config. */
export function authConfig(method: string, values: Record<string, string>): Record<string, string> {
	const keys = authFields(method).filter((f) => f !== 'auth_secret');
	return Object.fromEntries(keys.map((k) => [k, values[k]?.trim() ?? '']).filter(([, v]) => v));
}

export function toDraft(s?: SecretStore): StoreDraft {
	return {
		name: s?.name ?? '',
		address: s?.address ?? '',
		namespace: s?.namespace ?? '',
		caPem: s?.caPem ?? '',
		kvMounts: Object.entries(s?.kvMounts ?? {}).map(([mount, v]) => ({ mount, version: String(v) })),
		method: s?.authMethod ?? 'jwt',
		// every key defined: the form binds each field
		config: { role: '', mount: '', audience: '', role_id: '', ...s?.authConfig },
		secret: '',
		poolIds: [...(s?.poolIds ?? [])]
	};
}

export function fromDraft(d: StoreDraft): StoreInput {
	return {
		address: d.address.trim(),
		namespace: d.namespace.trim(),
		caPem: d.caPem.trim(),
		kvMounts: Object.fromEntries(d.kvMounts.filter((r) => r.mount.trim()).map((r) => [r.mount.trim(), Number(r.version)])),
		authMethod: d.method,
		authConfig: authConfig(d.method, d.config),
		// jwt and kubernetes take none: the server refuses a secret there
		authSecret: authFields(d.method).includes('auth_secret') ? d.secret.trim() : '',
		poolIds: d.poolIds
	};
}

/**
 * The method takes a secret and the server would not keep the stored one: a new
 * store, none stored, or another method, address or ca_pem (Ruling G7).
 */
export function secretRequired(d: StoreDraft, s?: SecretStore): boolean {
	if (!authFields(d.method).includes('auth_secret')) return false;
	return !s?.hasAuthSecret || s.authMethod !== d.method || s.address !== d.address.trim() || s.caPem !== d.caPem.trim();
}
