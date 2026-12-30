import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
import type { BadgeTone } from '#lib/ui/index.js';

/** An instance the version policy rates below ok; version is the last one the server accepted ('' when none). */
export type Outdated = { id: string; pool: string; host: string; version: string; status: 'unsupported' | 'deprecated' };

const tones: Record<string, BadgeTone> = { unsupported: 'alert', deprecated: 'upcoming' };

/** The badge tone of a version status; ok and an empty status have none. */
export const versionTone = (status: string): BadgeTone | undefined => tones[status];

/** The instances of all pools with a deprecated or unsupported version, refused ones first. */
export function outdated(pools: Gateway[]): Outdated[] {
	const all = pools.flatMap((p) => p.instances.map((i) => ({ id: i.id, pool: p.name, host: i.hostname, version: i.version, status: i.versionStatus })));
	return (['unsupported', 'deprecated'] as const).flatMap((status) => all.filter((o) => o.status === status).map((o) => ({ ...o, status })));
}
