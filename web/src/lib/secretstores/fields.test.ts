import { expect, test } from 'vitest';
import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { SecretStoreKindSchema, SecretStoreSchema } from '#lib/gen/werbot/v1/secret_store_pb.js';
import { storeKinds } from '#lib/ext/secretstores.js';
import { authConfig, authFields, fromDraft, kindFields, locked, offeredKinds, refSchemes, secretRequired, templateAddress, toDraft, withConfig, withKind } from './fields.js';

const stored = (over: Exclude<MessageInitShape<typeof SecretStoreSchema>, { $typeName: string }> = {}) =>
	create(SecretStoreSchema, {
		id: '019d0000-0000-7000-8000-0000000000a1',
		name: 'main',
		kind: 'vault',
		address: 'https://vault.example.com:8200',
		caPem: '',
		kvMounts: { secret: 2 },
		authMethod: 'approle',
		authConfig: { role_id: 'r1', mount: 'approle' },
		hasAuthSecret: true,
		poolIds: ['p1'],
		...over
	});

test('authFields per method', () => {
	expect(authFields('jwt')).toEqual(['role', 'mount', 'audience']);
	expect(authFields('kubernetes')).toEqual(['role', 'mount']);
	expect(authFields('approle')).toEqual(['role_id', 'mount', 'auth_secret']);
	expect(authFields('token')).toEqual(['auth_secret']);
	expect(authFields('x')).toEqual([]);
});

test('authConfig keeps method keys', () => {
	expect(authConfig('approle', { role_id: 'r', role: 'x', auth_secret: 's' })).toEqual({ role_id: 'r' });
	expect(authConfig('jwt', { role: 'gw', mount: '' })).toEqual({ role: 'gw' });
	expect(authConfig('token', { auth_secret: 's', role: 'x' })).toEqual({});
	expect(authConfig('x', { role: 'gw' })).toEqual({});
});

test('a new store logs in with a workload JWT and has no secret', () => {
	expect(toDraft()).toMatchObject({ name: '', method: 'jwt', secret: '', kvMounts: [], poolIds: [] });
});

test('draft keeps a stored store; the secret field stays empty', () => {
	const d = toDraft(stored());
	expect(d).toMatchObject({ name: 'main', method: 'approle', address: 'https://vault.example.com:8200', secret: '', poolIds: ['p1'] });
	expect(d.config).toMatchObject({ role_id: 'r1', mount: 'approle', role: '' });
	expect(d.kvMounts).toEqual([{ mount: 'secret', version: '2' }]);
});

test('fromDraft never sends a secret for jwt or kubernetes', () => {
	for (const method of ['jwt', 'kubernetes']) {
		const input = fromDraft({ ...toDraft(), method, secret: 'typed', config: { role: 'gw' }, address: ' https://v:8200 ' });
		expect(input.authSecret, method).toBe('');
		expect(input.authConfig).toEqual({ role: 'gw' });
		expect(input.address).toBe('https://v:8200');
	}
	expect(fromDraft({ ...toDraft(), method: 'token', secret: ' t ' }).authSecret).toBe('t');
});

test('fromDraft maps kv mount rows and drops empty ones', () => {
	const input = fromDraft({ ...toDraft(), kvMounts: [{ mount: ' secret ', version: '2' }, { mount: 'old', version: '1' }, { mount: ' ', version: '2' }] });
	expect(input.kvMounts).toEqual({ secret: 2, old: 1 });
	expect('name' in input).toBe(false);
});

test('the secret is asked again unless the server keeps the stored one', () => {
	const s = stored();
	const d = toDraft(s);
	// a new approle or token store, or one without a stored secret
	expect(secretRequired({ ...toDraft(), method: 'approle' })).toBe(true);
	expect(secretRequired({ ...toDraft(), method: 'token' })).toBe(true);
	expect(secretRequired(d, stored({ hasAuthSecret: false }))).toBe(true);
	// same method, address and ca_pem: an empty field keeps it
	expect(secretRequired(d, s)).toBe(false);
	// a changed method, address or ca_pem needs it again (Ruling G7)
	expect(secretRequired({ ...d, method: 'token' }, s)).toBe(true);
	expect(secretRequired({ ...d, address: 'https://other:8200' }, s)).toBe(true);
	expect(secretRequired({ ...d, caPem: '-----BEGIN CERTIFICATE-----' }, s)).toBe(true);
	// jwt and kubernetes take none
	expect(secretRequired({ ...d, method: 'jwt' }, s)).toBe(false);
	expect(secretRequired({ ...toDraft(), method: 'kubernetes' })).toBe(false);
});

// a registry form as an edition overlay adds one; "nofrm" is listed by the server without a form
const region = { key: 'region', label: () => 'Region' };
storeKinds.push({
	kind: 'fake_sm',
	label: () => 'Fake',
	address: { placeholder: 'https://fake.example.test' },
	methods: { cert: [region], static: [{ key: 'key_id', label: () => 'Key ID', required: true }, { key: 'auth_secret', label: () => 'Key', secret: true }] }
});
const kinds = [
	create(SecretStoreKindSchema, { kind: 'vault', scheme: 'vault', authMethods: [{ name: 'jwt', material: 'jwt' }] }),
	create(SecretStoreKindSchema, {
		kind: 'fake_sm',
		scheme: 'fake',
		feature: 'cloud_secrets',
		authMethods: [
			{ name: 'cert', material: 'cert' },
			{ name: 'static', material: 'secret' }
		]
	}),
	create(SecretStoreKindSchema, { kind: 'nofrm', scheme: 'nofrm', feature: 'cloud_secrets', authMethods: [{ name: 'static', material: 'secret' }] })
];
const licensed = { features: ['cloud_secrets'], status: 'active' };

const storedKind = (over: Exclude<MessageInitShape<typeof SecretStoreSchema>, { $typeName: string }> = {}) =>
	create(SecretStoreSchema, {
		id: '019d0000-0000-7000-8000-0000000000b1',
		name: 'fake',
		kind: 'fake_sm',
		address: 'https://fake.example.test',
		authMethod: 'static',
		authConfig: { key_id: 'k1' },
		hasAuthSecret: true,
		poolIds: ['p1'],
		...over
	});

test('kindFields from registry', () => {
	expect(kindFields('fake_sm', 'cert')).toEqual([region]);
	expect(kindFields('fake_sm', 'x')).toEqual([]);
	expect(kindFields('unknown', 'cert')).toEqual([]);
	expect(kindFields('vault', 'jwt')).toEqual([]);
});

test('refSchemes', () => {
	expect(refSchemes([{ scheme: 'vault' }, { scheme: 'aws' }])).toEqual(['vault://', 'aws://']);
	expect(refSchemes([])).toEqual(['vault://']);
});

test('offered kinds: vault, then licensed kinds with a form', () => {
	expect(offeredKinds(kinds, licensed)).toEqual(['vault', 'fake_sm']);
	expect(offeredKinds(kinds, { features: [], status: 'active' })).toEqual(['vault']);
	expect(offeredKinds(kinds, { ...licensed, status: 'expired' })).toEqual(['vault']);
	expect(offeredKinds([], licensed)).toEqual(['vault']);
});

test('a store of a kind not offered is read-only; vault never', () => {
	expect(locked('vault', [], { features: [], status: 'expired' })).toBe(false);
	expect(locked('fake_sm', kinds, licensed)).toBe(false);
	expect(locked('fake_sm', kinds, { ...licensed, status: 'expired' })).toBe(true);
	expect(locked('fake_sm', kinds, { features: [], status: 'active' })).toBe(true);
	expect(locked('nofrm', kinds, licensed)).toBe(true);
});

test('another kind starts its first login method without values', () => {
	const typed = { ...toDraft(), config: { role: 'gw' }, secret: 'typed' };
	expect(withKind(typed, 'fake_sm', kinds)).toMatchObject({ kind: 'fake_sm', method: 'cert', config: {}, secret: '' });
	expect(withKind(typed, 'vault', kinds)).toMatchObject({ kind: 'vault', method: 'jwt', secret: '' });
	expect(withKind(typed, 'vault', kinds).config).toMatchObject({ role: '' });
});

test('fromDraft of another kind sends only its fields and no vault settings', () => {
	const d = { ...withKind(toDraft(), 'fake_sm', kinds), method: 'static', namespace: 'ns', kvMounts: [{ mount: 'kv', version: '2' }] };
	const input = fromDraft({ ...d, config: { key_id: ' k ', role: 'r', auth_secret: 'x' }, secret: ' s ' }, kinds);
	expect(input).toMatchObject({ namespace: '', kvMounts: {}, authMethod: 'static', authConfig: { key_id: 'k' }, authSecret: 's' });
	// a method whose material is not a secret never sends one
	expect(fromDraft({ ...d, method: 'cert', config: { region: 'eu' }, secret: 'typed' }, kinds)).toMatchObject({ authConfig: { region: 'eu' }, authSecret: '' });
});

test('another kind asks the secret again when its auth_config changes', () => {
	const s = storedKind();
	const d = toDraft(s);
	expect(d.kind).toBe('fake_sm');
	expect(secretRequired(d, s, kinds)).toBe(false);
	expect(secretRequired({ ...d, config: { key_id: 'k2' } }, s, kinds)).toBe(true);
	expect(secretRequired({ ...d, address: 'https://other.example.test' }, s, kinds)).toBe(true);
	expect(secretRequired(d, storedKind({ hasAuthSecret: false }), kinds)).toBe(true);
	expect(secretRequired({ ...d, method: 'cert' }, s, kinds)).toBe(false);
});

// a kind whose address follows its region, as aws_sm
storeKinds.push({
	kind: 'tpl_sm',
	label: () => 'Template',
	address: { placeholder: '', template: 'https://sm.{region}.example.test' },
	methods: { cert: [region] }
});

test('templateAddress fills the template; empty without one or with an empty value', () => {
	expect(templateAddress('tpl_sm', { region: ' eu-central-1 ' })).toBe('https://sm.eu-central-1.example.test');
	expect(templateAddress('tpl_sm', { region: '' })).toBe('');
	expect(templateAddress('tpl_sm', {})).toBe('');
	expect(templateAddress('fake_sm', { region: 'eu-central-1' })).toBe('');
	expect(templateAddress('vault', { region: 'eu-central-1' })).toBe('');
});

test('withConfig: an empty or following address follows the template; a typed one stays', () => {
	const d = { ...toDraft(), kind: 'tpl_sm', method: 'cert', config: {}, address: '' };
	const eu = withConfig(d, 'region', 'eu-central-1');
	expect(eu).toMatchObject({ config: { region: 'eu-central-1' }, address: 'https://sm.eu-central-1.example.test' });
	expect(withConfig(eu, 'region', 'us-east-1').address).toBe('https://sm.us-east-1.example.test');
	expect(withConfig(eu, 'region', '').address).toBe('');
	const typed = { ...eu, address: 'https://vpce.example.test' };
	expect(withConfig(typed, 'region', 'us-east-1')).toMatchObject({ config: { region: 'us-east-1' }, address: 'https://vpce.example.test' });
	// a kind without a template never touches the address
	const fake = { ...toDraft(), kind: 'fake_sm', method: 'cert', config: {}, address: '' };
	expect(withConfig(fake, 'region', 'eu-central-1')).toMatchObject({ config: { region: 'eu-central-1' }, address: '' });
	expect(d.config).toEqual({});
});
