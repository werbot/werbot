import { expect, test } from 'vitest';
import type { Gateway, GatewayInstance } from '#lib/gen/werbot/v1/gateway_pb.js';
import type { AccessibleResource, Resource } from '#lib/gen/werbot/v1/resource_pb.js';
import { ACTIVE_PAGE, activeLabel, appsOf, mcpCallback, onlineCount, onlyKind, unhealthy, type Slot } from './dashboard';

const res = (name: string, error?: string) => ({ name, health: error === undefined ? undefined : { error } }) as Resource;
const pool = (online: boolean) => ({ online }) as Gateway;
const instance = (online: boolean) => ({ online }) as GatewayInstance;

test('active count caps at one page', () => {
	expect(ACTIVE_PAGE).toBe(200);
	expect(activeLabel(0)).toBe('0');
	expect(activeLabel(199)).toBe('199');
	expect(activeLabel(200)).toBe('200+');
});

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

const acc = (name: string, kinds: string[]) => ({ name, kinds }) as AccessibleResource;

test('onlyKind keeps the resources of one kind and passes loading and error through', () => {
	const ok: Slot<AccessibleResource[]> & { state: 'ok' } = { state: 'ok', value: [acc('a', ['terminal']), acc('b', ['http', 'stream']), acc('c', ['terminal', 'http'])] };
	expect(onlyKind(ok, 'terminal')).toEqual({ state: 'ok', value: [ok.value[0], ok.value[2]] });
	expect(onlyKind(ok, 'http')).toEqual({ state: 'ok', value: [ok.value[1], ok.value[2]] });
	const loading = { state: 'loading' } as const;
	const failed = { state: 'error', retry: () => {} } as const;
	expect(onlyKind(loading, 'http')).toBe(loading);
	expect(onlyKind(failed, 'http')).toBe(failed);
});

test('the applications card lists http resources and cloud consoles, which have no kinds', () => {
	const list = [
		{ name: 'web', type: 'site', kinds: ['stream', 'http'] },
		{ name: 'shell', type: 'ssh', kinds: ['terminal'] },
		{ name: 'gcp', type: 'gcp_console', kinds: [] },
		{ name: 'azure', type: 'azure_portal', kinds: [] }
	] as unknown as AccessibleResource[];
	const apps = appsOf({ state: 'ok', value: list }, false);
	expect(apps.state === 'ok' && apps.value.map((r) => r.name)).toEqual(['web', 'gcp', 'azure']);
	expect(appsOf({ state: 'ok', value: list }, true)).toEqual({ state: 'ok', value: [] }); // support
	expect(appsOf({ state: 'loading' }, false)).toEqual({ state: 'loading' });
});

test('a kubernetes resource has no open action: it is http for kubectl only', () => {
	const list = [{ name: 'k8s', type: 'kubernetes', kinds: ['http', 'stream'] }] as unknown as AccessibleResource[];
	expect(appsOf({ state: 'ok', value: list }, false)).toEqual({ state: 'ok', value: [] });
});
