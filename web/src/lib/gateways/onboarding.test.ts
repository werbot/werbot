import { expect, test } from 'vitest';
import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
import { connectedInstance, hostTokenName, poolResource, serverURL } from './onboarding';

const pool = (id: string, instances: { hostname: string; version: string; online: boolean }[]) => ({ id, instances }) as unknown as Gateway;
const ts = (s: number) => ({ seconds: BigInt(s), nanos: 0 });
const res = (name: string, gatewayId: string, at?: number) => ({ name, gatewayId, createdAt: at === undefined ? undefined : ts(at) }) as unknown as Resource;
const newPool = { id: 'new', createdAt: ts(100) } as unknown as Gateway;

test('an instance counts only when it is online and in the new pool', () => {
	const list = [
		pool('other', [{ hostname: 'x', version: '1.5.0', online: true }]),
		pool('new', [
			{ hostname: 'off', version: '1.5.0', online: false },
			{ hostname: 'on', version: '1.5.0', online: true }
		])
	];
	expect(connectedInstance(list, 'new')?.hostname).toBe('on');
	expect(connectedInstance(list.slice(0, 1), 'new')).toBeUndefined();
	expect(connectedInstance([pool('new', [{ hostname: 'off', version: '', online: false }])], 'new')).toBeUndefined();
});

test('the resource is found by the pool and its age, not by a name', () => {
	const list = [res('a', 'other', 200), res('web-01', 'new', 150)];
	expect(poolResource(list, newPool)?.name).toBe('web-01');
	expect(poolResource(list, { ...newPool, id: 'none' } as Gateway)).toBeUndefined();
});

test('a resource the pool took over when it was created is not the host', () => {
	const list = [res('old-db', 'new', 10), res('web-01', 'new', 100)];
	expect(poolResource(list.slice(0, 1), newPool)).toBeUndefined();
	expect(poolResource(list, newPool)?.name).toBe('web-01'); // created at the same second as the pool counts
	expect(poolResource([res('no-date', 'new')], newPool)).toBeUndefined();
});

test('the server address comes from the relay URL: scheme, host with port and a path of the server, not the relay path', () => {
	expect(serverURL('wss://werbot.example.com/v1/ssh/0192', 'http://fallback')).toBe('https://werbot.example.com');
	expect(serverURL('ws://10.0.0.5:8080/v1/ssh/0192', 'https://fallback')).toBe('http://10.0.0.5:8080');
	expect(serverURL('wss://user:pw@werbot.example.com/v1/ssh/x?a=b', 'https://fallback')).toBe('https://werbot.example.com');
	expect(serverURL('wss://example.com/werbot/v1/ssh/0192', 'https://fallback')).toBe('https://example.com/werbot');
	expect(serverURL('wss://werbot.example.com/v1/ssh/0192?a=b', 'https://fallback')).toBe('https://werbot.example.com');
	expect(serverURL('', 'https://fallback')).toBe('https://fallback');
});

test('the host token name stays within 63 characters', () => {
	expect(hostTokenName('prod')).toBe('prod-host');
	expect(hostTokenName('p'.repeat(63))).toBe(`${'p'.repeat(58)}-host`);
	expect(hostTokenName('p'.repeat(63))).toHaveLength(63);
});
