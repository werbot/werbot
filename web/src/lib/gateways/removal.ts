import type { GatewayInstance } from '#lib/gen/werbot/v1/gateway_pb.js';
import { m } from '#lib/paraglide/messages.js';

/** The question before instances are removed: text, and how many sessions they run that will end. */
export function removalText(text: string, instances: Pick<GatewayInstance, 'activeSessions'>[]): string {
	const count = instances.reduce((n, i) => n + i.activeSessions, 0);
	return count > 0 ? `${text} ${m.gateways_delete_sessions({ count })}` : text;
}
