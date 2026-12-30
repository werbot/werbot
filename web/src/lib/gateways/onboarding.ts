import { timestampMs } from '@bufbuild/protobuf/wkt';
import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';

/** The first online instance of the pool, or undefined while none has connected. */
export const connectedInstance = (pools: Gateway[], poolId: string) => pools.find((p) => p.id === poolId)?.instances.find((i) => i.online);

/**
 * The first resource of the pool created at or after the pool. The first pool of an organization takes over
 * every resource that had none, so the pool alone is no filter: those are older than the pool.
 */
export const poolResource = (list: Resource[], pool: Gateway) => {
	const since = pool.createdAt ? timestampMs(pool.createdAt) : 0;
	return list.find((r) => r.gatewayId === pool.id && !!r.createdAt && timestampMs(r.createdAt) >= since);
};

/** The server address a gateway enrolls with is the one the relay URL is built from (WERBOT_WEB_URL, with its path), not the one of the browser. */
export function serverURL(relayUrl: string, fallback: string): string {
	try {
		const u = new URL(relayUrl);
		return `${u.protocol === 'wss:' ? 'https:' : 'http:'}//${u.host}${u.pathname.replace(/\/v1\/ssh\/[^/]*$/, '')}`;
	} catch {
		return fallback;
	}
}

// a host join token name is at most 63 characters, as long as a pool name
export const hostTokenName = (pool: string) => `${pool.slice(0, 58)}-host`;
