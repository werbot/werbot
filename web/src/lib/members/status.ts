import type { Member } from '#lib/gen/werbot/v1/member_pb.js';
import { m } from '#lib/paraglide/messages.js';

const sources: Record<string, () => string> = { scim: m.members_source_scim, ssf: m.members_source_ssf, idp: m.members_source_idp };

/**
 * memberStatus tells whether a membership is disabled and, for a disabled one, the source that disabled it as a
 * label ("SCIM", "SSF", "identity provider"); an unknown source shows as is.
 */
export const memberStatus = (member: Member): { disabled: boolean; reason: string } =>
	member.disabledAt
		? { disabled: true, reason: sources[member.disabledReason]?.() ?? member.disabledReason }
		: { disabled: false, reason: '' };
