import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';

/** True when a pool has no SSH address but a WebSocket or relay URL: only `werbot ssh` and `werbot connect` reach it. */
export const clientOnly = (pool?: Pick<Gateway, 'sshAddress' | 'wsUrl' | 'relayUrl'>): boolean => !!pool && !pool.sshAddress && !!(pool.wsUrl || pool.relayUrl);
