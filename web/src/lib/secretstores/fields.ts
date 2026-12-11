import type { MessageInitShape } from '@bufbuild/protobuf';
import type { SecretStore, SecretStoreKind, UpdateSecretStoreRequestSchema } from '#lib/gen/werbot/v1/secret_store_pb.js';
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';
import { storeKinds } from '#lib/ext/secretstores.js';

export const METHODS = ['jwt', 'kubernetes', 'approle', 'token'] as const;

export type AuthField = 'role' | 'mount' | 'audience' | 'role_id' | 'auth_secret';

const FIELDS: Record<string, AuthField[]> = {
	jwt: ['role', 'mount', 'audience'],
	kubernetes: ['role', 'mount'],
	approle: ['role_id', 'mount', 'auth_secret'],
	token: ['auth_secret']
};

/**
 * One field of a store kind's form: an auth_config key, or (secret) the write-only auth secret's label.
 * half: a short field; two consecutive half fields share a row (#lib/fieldRows).
 */
export type StoreField = { key: string; label: () => string; required?: boolean; placeholder?: string; secret?: boolean; half?: boolean };

/** The form of a store kind other than vault (#lib/ext/secretstores): its login methods' fields by method. */
export type StoreKindForm = {
	kind: string;
	label: () => string;
	/** template: the address from auth_config values, {key} each (e.g. https://secretsmanager.{region}.amazonaws.com) */
	address: { placeholder: string; template?: string };
	methods: Record<string, StoreField[]>;
	/** a method without a label shows its name */
	methodLabels?: Record<string, () => string>;
};

type Features = Pick<GetFeaturesResponse, 'features' | 'status'>;

/** A KV mount row as the form shows it: version "1" or "2". */
export interface MountRow {
	mount: string;
	version: string;
}

/** The store form: name only on create; secret is write only (empty may keep the stored one, see secretRequired). */
export interface StoreDraft {
	name: string;
	/** fixed once stored */
	kind: string;
	address: string;
	namespace: string;
	caPem: string;
	kvMounts: MountRow[];
	method: string;
	/** auth_config values by key (vault: role, mount, audience, role_id) */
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
	return pick(
		authFields(method).filter((f) => f !== 'auth_secret'),
		values
	);
}

// pick keeps keys of values, trimmed, without empty values.
const pick = (keys: string[], values: Record<string, string>) => Object.fromEntries(keys.map((k) => [k, values[k]?.trim() ?? '']).filter(([, v]) => v));

/** The registry form of a kind other than vault; none for vault or a kind without one. */
export const kindForm = (kind: string) => storeKinds.find((f) => f.kind === kind);

/** The fields of a login method of a kind other than vault, from its registry form; none without one. */
export function kindFields(kind: string, method: string): StoreField[] {
	return kindForm(kind)?.methods[method] ?? [];
}

/** The kind's address template filled from config; "" without a template or with an empty value. */
export function templateAddress(kind: string, config: Record<string, string>): string {
	let missing = false;
	const out = (kindForm(kind)?.address.template ?? '').replace(/\{(\w+)\}/g, (_, k: string) => {
		const v = config[k]?.trim() ?? '';
		missing ||= !v;
		return v;
	});
	return missing ? '' : out;
}

/** d with auth_config key set to value; an address that is empty or still the kind's template address follows the new values. */
export function withConfig(d: StoreDraft, key: string, value: string): StoreDraft {
	const config = { ...d.config, [key]: value };
	const address = d.address.trim();
	// without a template templateAddress is "": only an empty address "follows", and stays empty
	const follows = !address || address === templateAddress(d.kind, d.config);
	return { ...d, config, address: follows ? templateAddress(d.kind, config) : d.address };
}

/** The reference prefixes of kinds (ListSecretStoreKinds): <scheme>://; vault:// without any. */
export function refSchemes(kinds: Pick<SecretStoreKind, 'scheme'>[]): string[] {
	return kinds.length ? kinds.map((k) => `${k.scheme}://`) : ['vault://'];
}

/** The kinds a store may be created with: vault, then the kinds with a form whose feature a license that has not expired holds. */
export function offeredKinds(kinds: SecretStoreKind[], f: Features): string[] {
	const licensed = (k: SecretStoreKind) => !k.feature || (f.status !== 'expired' && f.features.includes(k.feature));
	return ['vault', ...kinds.filter((k) => k.kind !== 'vault' && kindForm(k.kind) && licensed(k)).map((k) => k.kind)];
}

/** A store whose kind is not offered (gone, without a form, unlicensed or expired): its settings are read-only; it can be deleted. */
export function locked(kind: string, kinds: SecretStoreKind[], f: Features): boolean {
	return !offeredKinds(kinds, f).includes(kind);
}

/** The login methods of a kind: vault's own, else the server's (ListSecretStoreKinds). */
export function methodsOf(kind: string, kinds: SecretStoreKind[]): string[] {
	return kind === 'vault' ? [...METHODS] : (kinds.find((k) => k.kind === kind)?.authMethods.map((m) => m.name) ?? []);
}

/** d with another kind: its first login method, no auth values and no secret. */
export function withKind(d: StoreDraft, kind: string, kinds: SecretStoreKind[]): StoreDraft {
	const base = toDraft();
	return { ...d, kind, method: kind === 'vault' ? base.method : (methodsOf(kind, kinds)[0] ?? ''), config: kind === 'vault' ? base.config : {}, secret: '' };
}

/** The method logs in with a secret: vault by its fields, other kinds by the method's material. */
export function takesSecret(d: Pick<StoreDraft, 'kind' | 'method'>, kinds: SecretStoreKind[]): boolean {
	if (d.kind === 'vault') return authFields(d.method).includes('auth_secret');
	return kinds.find((k) => k.kind === d.kind)?.authMethods.find((m) => m.name === d.method)?.material === 'secret';
}

// kindConfig is the auth_config of a kind other than vault: its form's fields of the method, the secret excluded.
const kindConfig = (d: StoreDraft) =>
	pick(
		kindFields(d.kind, d.method)
			.filter((f) => !f.secret)
			.map((f) => f.key),
		d.config
	);

export function toDraft(s?: SecretStore): StoreDraft {
	return {
		name: s?.name ?? '',
		kind: s?.kind || 'vault',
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

/** The input of d; kinds (ListSecretStoreKinds) tell which methods of other kinds take a secret. Namespace and KV mounts are vault only. */
export function fromDraft(d: StoreDraft, kinds: SecretStoreKind[] = []): StoreInput {
	const vault = d.kind === 'vault';
	return {
		address: d.address.trim(),
		namespace: vault ? d.namespace.trim() : '',
		caPem: d.caPem.trim(),
		kvMounts: vault ? Object.fromEntries(d.kvMounts.filter((r) => r.mount.trim()).map((r) => [r.mount.trim(), Number(r.version)])) : {},
		authMethod: d.method,
		authConfig: vault ? authConfig(d.method, d.config) : kindConfig(d),
		// jwt and kubernetes take none: the server refuses a secret there
		authSecret: takesSecret(d, kinds) ? d.secret.trim() : '',
		poolIds: d.poolIds
	};
}

/**
 * The method takes a secret and the server would not keep the stored one: a new
 * store, none stored, or another method, address or ca_pem (Ruling G7); other
 * kinds than vault also another auth_config.
 */
export function secretRequired(d: StoreDraft, s?: SecretStore, kinds: SecretStoreKind[] = []): boolean {
	if (!takesSecret(d, kinds)) return false;
	if (!s?.hasAuthSecret || s.authMethod !== d.method || s.address !== d.address.trim() || s.caPem !== d.caPem.trim()) return true;
	return d.kind !== 'vault' && !sameConfig(s.authConfig, kindConfig(d));
}

const sameConfig = (a: Record<string, string>, b: Record<string, string>) =>
	Object.keys(a).length === Object.keys(b).length && Object.entries(a).every(([k, v]) => b[k] === v);
