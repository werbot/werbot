import { expect, test } from 'vitest';
import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { SecretStoreSchema } from '#lib/gen/werbot/v1/secret_store_pb.js';
import { authConfig, authFields, fromDraft, secretRequired, toDraft } from './fields.js';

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
