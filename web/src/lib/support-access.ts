// Support access (SupportAccessService) as the pages show it.
import { timestampMs } from '@bufbuild/protobuf/wkt';
import type { BadgeTone } from '#lib/ui/index.js';
import { fmt } from '#lib/format.js';
import type { GetSessionResponse } from '#lib/gen/werbot/v1/auth_pb.js';
import type { SupportAccessRequest } from '#lib/gen/werbot/v1/support_access_pb.js';
import { m } from '#lib/paraglide/messages.js';

/**
 * SupportAccessRequest.requester_name in its parts: "name (login)", or the login alone. Neither a name nor a login
 * has a bracket (supportaccess shownName), so the login cannot be faked by the name.
 */
export function requester(shown: string): { name: string; login: string } {
	const [, name = '', login = shown] = /^(.*) \(([^()]*)\)$/s.exec(shown) ?? [];
	return { name, login };
}

/** A banner for each access to the organization that the server names, the next to end first; expires is in ms. */
export function supportBanners(s: Pick<GetSessionResponse, 'supportAccess'>): { id: string; text: string; msp: boolean; expires: number }[] {
	return s.supportAccess
		.map((a) => {
			const words = a.mspName ? m.support_access_banner_msp : a.emergency ? m.support_access_banner_emergency : m.support_access_banner;
			return {
				id: a.requestId,
				text: words({ user: a.user, msp: a.mspName, time: fmt(a.expiresAt) }),
				msp: a.mspName !== '',
				expires: a.expiresAt ? timestampMs(a.expiresAt) : 0
			};
		})
		.sort((a, b) => a.expires - b.expires);
}

/**
 * Of a session of support, the ids of the caller's own requests among the accesses that go on; null in any other
 * session. Only an instance admin has one, or an admin of the MSP, whom the login tells from the members of the
 * organization: a login never changes. A list that cannot be read counts as support, with no id: the pages hide more,
 * the server decides anyway. A blocked organization has no list: there the login alone tells, so that an instance admin
 * whose own organization it is keeps the console.
 */
export async function ownAccesses(
	s: Pick<GetSessionResponse, 'instanceAdmin' | 'organizationState' | 'supportAccess' | 'user'>,
	list: (req: { mine: boolean; status: string }) => Promise<{ requests: { id: string }[] }>
): Promise<string[] | null> {
	const byLogin = s.supportAccess.filter((a) => requester(a.user).login === s.user?.login);
	if (s.organizationState === 'blocked') return byLogin.length > 0 ? byLogin.map((a) => a.requestId) : null;
	if (!byLogin.some((a) => a.mspName) && !(s.instanceAdmin && s.supportAccess.length > 0)) return null;
	try {
		const { requests } = await list({ mine: true, status: 'active' });
		const own = s.supportAccess.map((a) => a.requestId).filter((id) => requests.some((r) => r.id === id));
		return own.length > 0 ? own : null;
	} catch {
		return [];
	}
}

const statuses: Record<string, [BadgeTone, () => string]> = {
	pending: ['upcoming', m.support_access_status_pending],
	active: ['accent', m.support_access_status_active],
	denied: ['alert', m.support_access_status_denied],
	expired: ['ghost', m.support_access_status_expired],
	revoked: ['alert', m.support_access_status_revoked],
	ended: ['ghost', m.support_access_status_ended]
};

export const statusTone = (status: string): BadgeTone => statuses[status]?.[0] ?? 'ghost';
export const statusName = (status: string): string => statuses[status]?.[1]() ?? status;

export type SupportTab = 'pending' | 'active' | 'history';

/** The tab of the customer's page that lists a request of status. */
export const tabOf = (status: string): SupportTab => (status === 'pending' || status === 'active' ? status : 'history');

/** Only an owner approves, denies, revokes and changes the settings of the page; role is that of #lib/features roleName. */
export const canDecide = (role: string): boolean => role === 'owner';

/** text of a command; where the server left it empty for support (text_hidden), the words that say so. */
export const hiddenText = (text: string, hidden: boolean): string => text || (hidden ? m.support_hidden_text() : '');

/** The time that the status of a request is about: the deadline to decide, the end of the access or the denial. */
export const requestTime = (r: Pick<SupportAccessRequest, 'status' | 'expiresAt' | 'decidedAt'>) => (r.status === 'denied' ? r.decidedAt : r.expiresAt);

/** The caption of requestTime for the requests of a tab. */
export const timeLabel = (tab: SupportTab): string =>
	({ pending: m.requests_expires, active: m.support_access_ends, history: m.support_access_closed })[tab]();
