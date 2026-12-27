import { timestampFromMs, timestampMs } from '@bufbuild/protobuf/wkt';
import type { BadgeTone } from '#lib/ui/index.js';
import type { OrgDomain } from '#lib/gen/werbot/v1/organization_pb.js';
import { fmtDay } from '#lib/format.js';
import { m } from '#lib/paraglide/messages.js';

/** How long the checks may miss the record of a verified domain before its verification ends: 7 days (the org_domain.check job). */
const GRACE_MS = 7 * 86_400_000;

/** The DNS TXT record that proves the domain: the owner adds it at the DNS provider, the server looks it up. */
export function txtRecord(d: Pick<OrgDomain, 'domain' | 'token'>): { name: string; value: string } {
	return { name: `_werbot-challenge.${d.domain}`, value: `werbot-verify=${d.token}` };
}

/** The badge and the line under it: waits for the record, verified (last check), or verified with the record missing (until when). */
export function domainStatus(d: OrgDomain): { tone: BadgeTone; label: string; detail: string } {
	if (!d.verifiedAt) return { tone: 'upcoming', label: m.domains_status_pending(), detail: m.domains_pending_hint() };
	if (!d.missingSince) return { tone: 'accent', label: m.domains_status_verified(), detail: m.domains_checked({ day: fmtDay(d.checkedAt ?? d.verifiedAt) }) };
	const until = timestampFromMs(timestampMs(d.missingSince) + GRACE_MS);
	return { tone: 'alert', label: m.domains_status_missing(), detail: m.domains_missing_since({ since: fmtDay(d.missingSince), until: fmtDay(until) }) };
}

/**
 * Whether the organization has to verify a domain before an identity provider or SCIM brings in new people. That is so in a
 * cloud, where the plan of an organization has a name; elsewhere, and while the plan is unknown, nobody asks for the list.
 */
export async function domainNeeded(plan: string | undefined, list: () => Promise<{ domains: Pick<OrgDomain, 'verifiedAt'>[] }>): Promise<boolean> {
	return !!plan && !(await list()).domains.some((d) => d.verifiedAt);
}
