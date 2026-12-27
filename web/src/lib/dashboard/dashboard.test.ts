import { expect, test } from 'vitest';
import type { Gateway, GatewayInstance } from '#lib/gen/werbot/v1/gateway_pb.js';
import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
import { mcpCallback, onlineCount, unhealthy } from './dashboard';

const res = (name: string, error?: string) => ({ name, health: error === undefined ? undefined : { error } }) as Resource;
const pool = (online: boolean) => ({ online }) as Gateway;
const instance = (online: boolean) => ({ online }) as GatewayInstance;

test('unhealthy keeps resources with a health error, by name', () => {
	const list = [res('b', 'down'), res('a', ''), res('c'), res('a2', 'timeout')];
	expect(unhealthy(list).map((r) => r.name)).toEqual(['a2', 'b']);
});

test('online count counts online pools and instances', () => {
	expect(onlineCount([pool(true), pool(false), pool(true)])).toEqual({ online: 2, total: 3 });
	expect(onlineCount([instance(false), instance(true)])).toEqual({ online: 1, total: 2 });
	expect(onlineCount([])).toEqual({ online: 0, total: 0 });
});

test('the mcp callback notice keeps only plain names and error codes', () => {
	const q = (s: string) => mcpCallback(new URLSearchParams(s));
	expect(q('')).toEqual({ connected: '', error: '' });
	expect(q('mcp_connected=jira-prod')).toEqual({ connected: 'jira-prod', error: '' });
	expect(q('mcp_connected=%3Cb%3EJira')).toEqual({ connected: '', error: '' });
	expect(q('mcp_error=access_denied')).toEqual({ connected: '', error: 'access_denied' });
	expect(q('mcp_error=no%20way')).toEqual({ connected: '', error: 'server_error' });
});
