// The plan limits of the organization. They are looked up by name: the server
// may send a limit this web does not know, which is not shown; no entry means
// the plan has no such limit. child_organizations is left out on purpose: it
// concerns an MSP alone, and the refusal says what it is about.
import type { BannerTone } from '#lib/ui/index.js';
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';
import { m } from '#lib/paraglide/messages.js';

export const LIMITS = ['active_humans', 'active_agents', 'gateway_pools', 'audit_retention_days', 'recording_retention_days', 'relay_connections', 'own_storage'] as const;

const labels: Record<(typeof LIMITS)[number], () => string> = {
	active_humans: m.limit_active_humans,
	active_agents: m.limit_active_agents,
	gateway_pools: m.limit_gateway_pools,
	audit_retention_days: m.limit_audit_retention_days,
	recording_retention_days: m.limit_recording_retention_days,
	relay_connections: m.limit_relay_connections,
	own_storage: m.limit_own_storage
};

/** The label of a limit; a limit without one shows its name. */
export function limitLabel(name: string): string {
	return Object.hasOwn(labels, name) ? labels[name as keyof typeof labels]() : name;
}

// the limits GetFeatures also counts, each with its count and banner
const counted = [
	{ limit: 'active_humans', count: 'humans', text: m.limits_banner_active_humans },
	{ limit: 'active_agents', count: 'agents', text: m.limits_banner_active_agents }
] as const;

/** A banner for each full limit, for owners and admins. */
export function limitBanners(f: GetFeaturesResponse, role: string): { tone: BannerTone; text: string }[] {
	if (role !== 'owner' && role !== 'admin') return [];
	return counted.flatMap(({ limit, count, text }) => {
		const max = f.planLimits[limit];
		const used = f.usagePeriod?.[count];
		if (max === undefined || used === undefined || used < max) return [];
		return [{ tone: 'warning' as const, text: text({ used: String(used), max: String(max) }) }];
	});
}

/**
 * The limits of the plan, each with its value or Unlimited (own_storage:
 * Included or Not included); none when the plan
 * is unknown (no answer, an older server, a source of plans that is down).
 */
export function limitRows(f: GetFeaturesResponse): { label: string; value: string }[] {
	if (!f.planState) return [];
	return LIMITS.map((name) => ({ label: limitLabel(name), value: limitValue(name, f.planLimits[name]) }));
}

/** own_storage counts nothing: 0 forbids an own bucket, anything else, or no entry, allows it. */
export const ownStorageAllowed = (max: bigint | undefined) => max === undefined || max > 0n;

function limitValue(name: (typeof LIMITS)[number], value: bigint | undefined): string {
	if (name === 'own_storage') return ownStorageAllowed(value) ? m.usage_included() : m.usage_not_included();
	return value?.toString() ?? m.usage_unlimited();
}

/** The last `days` days up to now, today included. */
export function period(now: Date, days: number): { from: Date; to: Date } {
	return { from: new Date(now.getTime() - (days - 1) * 86_400_000), to: now };
}

/** The limit a server refusal names, null for any other message. */
export function planLimitName(message: string): string | null {
	return /^plan limit reached: (\w+)$/.exec(message)?.[1] ?? null;
}
