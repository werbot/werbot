import type { MessageInitShape } from '@bufbuild/protobuf';
import { durationFromMs, timestampDate } from '@bufbuild/protobuf/wkt';
import type { HostServiceCreateJoinTokenRequestSchema } from '#lib/gen/werbot/v1/host_pb.js';
import type { OrgCA } from '#lib/gen/werbot/v1/ca_pb.js';
import { parseLabelFilter } from '#lib/resources/labels.js';
import type { TabOption } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';

const DAY = 86_400_000;
// identity.RotationGrace: FinishRotation without force waits this long for pending hosts
const ROTATION_GRACE = 3 * DAY;

/** The tabs of /hosts and /hosts/tokens: two routes under one header. */
export const hostTabs = (): TabOption[] => [
	{ value: 'hosts', label: m.nav_hosts(), href: '/hosts' },
	{ value: 'tokens', label: m.hosts_tokens_link(), href: '/hosts/tokens' }
];

/** The command that enrolls a host; the join token goes to stdin, never into argv. */
export function enrollCommand(server: string): string {
	return `sudo werbot host enroll --server ${server} --token-file -`;
}

/** A host certificate with less than 7 days left (the expiry email goes out then too). */
export function certExpiresSoon(expiresAt: Date, now: Date): boolean {
	return expiresAt.getTime() - now.getTime() < 7 * DAY;
}

/** FinishRotation refuses without force while hosts are pending and the 72 h grace has not passed. */
export function rotationNeedsForce(ca: OrgCA, now: Date): boolean {
	if (ca.hostsPending <= 0 || !ca.rotationStartedAt) return false;
	return now.getTime() < timestampDate(ca.rotationStartedAt).getTime() + ROTATION_GRACE;
}

/** The target CA keys a manually set up target trusts: the next key only while the target CA rotates (Finish drops the current one). */
export function targetCaKeys(cas: OrgCA[]): { current: string; next: string } {
	const ca = cas.find((c) => c.purpose === 'target');
	return { current: ca?.publicKey ?? '', next: ca?.rotationState === 'rotating' ? ca.nextPublicKey : '' };
}

/** Every comma-separated label pair has a key and "=": parseLabelFilter would drop the others silently. */
export function labelsValid(text: string): boolean {
	return text.split(',').every((pair) => !pair.trim() || (pair.includes('=') && !!pair.split('=')[0].trim()));
}

export type JoinTokenForm = { name: string; labels: string; hours: string; maxUses: string };

/** CreateJoinToken from the form: empty hours leave expires_in unset (the server's 24 h), never 0s; empty max uses is no limit. */
export function joinTokenRequest(f: JoinTokenForm): MessageInitShape<typeof HostServiceCreateJoinTokenRequestSchema> {
	const hours = Number(f.hours);
	return {
		name: f.name.trim(),
		labels: parseLabelFilter(f.labels),
		expiresIn: hours > 0 ? durationFromMs(hours * 3_600_000) : undefined,
		maxUses: Number(f.maxUses) || 0
	};
}
