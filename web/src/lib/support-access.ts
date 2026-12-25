// Support access (SupportAccessService) as the pages show it.
import type { GetSessionResponse } from '#lib/gen/werbot/v1/auth_pb.js';

/**
 * Whether the session is one of support: one of the accesses that go on is the caller's own request. Only an instance
 * admin has one. A list that cannot be read counts as yes: the pages hide more, the server decides anyway.
 */
export async function inSupport(
	s: Pick<GetSessionResponse, 'instanceAdmin' | 'supportAccess'>,
	list: (req: { mine: boolean; status: string }) => Promise<{ requests: { id: string }[] }>
): Promise<boolean> {
	if (!s.instanceAdmin || s.supportAccess.length === 0) return false;
	try {
		const { requests } = await list({ mine: true, status: 'active' });
		return s.supportAccess.some((a) => requests.some((r) => r.id === a.requestId));
	} catch {
		return true;
	}
}
