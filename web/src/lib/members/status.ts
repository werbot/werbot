import { fmt } from '#lib/format.js';
import type { Member } from '#lib/gen/werbot/v1/member_pb.js';
import { m } from '#lib/paraglide/messages.js';

const sources: Record<string, () => string> = { scim: m.members_source_scim, ssf: m.members_source_ssf, idp: m.members_source_idp };

/**
 * memberStatus tells whether a membership is disabled and, for a disabled one, the source that disabled it as a
 * label ("SCIM", "SSF", "identity provider"); an unknown source shows as is. removing: an owner or admin is
 * removing the member, and the removal is not finished; another one finishes it, and nobody can reactivate the member.
 * A temporary membership of support that is over does not count as disabled: supportUntil says when it ended, and a new
 * request is the only way back.
 */
export const memberStatus = (member: Member): { disabled: boolean; removing: boolean; reason: string } =>
	member.disabledAt && !member.supportRequestId
		? {
				disabled: true,
				removing: member.disabledReason === 'removed',
				reason: sources[member.disabledReason]?.() ?? member.disabledReason
			}
		: { disabled: false, removing: false, reason: '' };

/** "Support until …" of the temporary membership that a support access gives, or its end before that time; '' for a regular member. */
export const supportUntil = (member: Member): string =>
	member.supportRequestId && member.expiresAt ? m.members_support_until({ time: fmt(member.disabledAt ?? member.expiresAt) }) : '';
