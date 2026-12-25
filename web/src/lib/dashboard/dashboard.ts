import { isConsole } from '#lib/apps/console.js';
import type { AccessibleResource, Resource } from '#lib/gen/werbot/v1/resource_pb.js';

// a card is pending until its call settles; a failed call only breaks its own card,
// which then offers to retry that call
export type Slot<T> = { state: 'loading' } | { state: 'error'; retry: () => void } | { state: 'ok'; value: T };

// a loading or failed slot passes through
const only = (slot: Slot<AccessibleResource[]>, keep: (r: AccessibleResource) => boolean): Slot<AccessibleResource[]> =>
	slot.state === 'ok' ? { state: 'ok', value: slot.value.filter(keep) } : slot;

/** The resources of an accessible-resources slot that have this kind. */
export const onlyKind = (slot: Slot<AccessibleResource[]>, kind: string) => only(slot, (r) => r.kinds.includes(kind));

/** What opens in the browser as an application: http resources, and cloud consoles, which have no kinds. Support opens none. */
export const appsOf = (slot: Slot<AccessibleResource[]>, support: boolean) => only(slot, (r) => !support && ((r.kinds.includes('http') && r.type !== 'kubernetes') || isConsole(r.type)));

// one page of active sessions is the most the counter can show
export const ACTIVE_PAGE = 200;

export function activeLabel(count: number): string {
	return count >= ACTIVE_PAGE ? `${ACTIVE_PAGE}+` : String(count);
}

export function unhealthy(list: Resource[]): Resource[] {
	return list.filter((r) => r.health?.error).sort((a, b) => a.name.localeCompare(b.name));
}

/** How many of the pools (or instances) are online. */
export function onlineCount(list: { online: boolean }[]): { online: number; total: number } {
	return { online: list.filter((g) => g.online).length, total: list.length };
}

/**
 * The notice of the upstream authorization callback (?mcp_connected=<resource> or ?mcp_error=<code>), plain text only:
 * a name outside ^[a-z0-9-]{1,63}$ is dropped, an error code outside ^[A-Za-z0-9_.-]{1,64}$ becomes server_error.
 */
export function mcpCallback(params: { get(name: string): string | null }): { connected: string; error: string } {
	const connected = params.get('mcp_connected') ?? '';
	const error = params.get('mcp_error');
	return {
		connected: /^[a-z0-9-]{1,63}$/.test(connected) ? connected : '',
		error: error === null ? '' : /^[A-Za-z0-9_.-]{1,64}$/.test(error) ? error : 'server_error'
	};
}
