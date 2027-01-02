import { Code, ConnectError } from '@connectrpc/connect';
import { redirect } from '@sveltejs/kit';
import { create } from '@bufbuild/protobuf';
import { auth, supportAccess, system } from '#lib/api.js';
import type { GetSessionResponse } from '#lib/gen/werbot/v1/auth_pb.js';
import { GetFeaturesResponseSchema } from '#lib/gen/werbot/v1/system_pb.js';
import { roleName } from '#lib/features.js';
import { blockedRedirect, roleRedirect } from '#lib/shell/nav.js';
import { ownAccesses } from '#lib/support-access.js';
import type { LayoutLoad } from './$types';

const ENROLL = '/profile/mfa';

export const load: LayoutLoad = async ({ url, untrack, depends }) => {
	// pages that change the license or the LLM settings invalidate 'app:features'
	depends('app:features');
	// no features is the safe fallback: extension items and Explain stay hidden
	const features = system.getFeatures({}).catch(() => create(GetFeaturesResponseSchema));
	let session: GetSessionResponse;
	try {
		session = await auth.getSession({});
	} catch (e) {
		// untracked: reading url would rerun this load on every navigation
		const next = untrack(() => url.pathname + url.search);
		if (ConnectError.from(e).code === Code.Unauthenticated) redirect(307, '/login?next=' + encodeURIComponent(next));
		throw e;
	}
	// The organization requires a second factor and the user has none: only the enrollment page is usable.
	// url is read (tracked) only here and below, so while this holds every navigation is checked and otherwise none reruns the load.
	if (session.mfaEnrollmentRequired && url.pathname !== ENROLL) redirect(307, ENROLL);
	// the same for a blocked organization, whose server refuses what every other page asks for
	const instead = session.organizationState === 'blocked' && blockedRedirect(url.pathname);
	if (instead) redirect(307, instead);
	// a page of managers, before it asks for anything. Untracked: an entry by the address is checked here and a link
	// inside the app by the layout, so that a member's navigation does not rerun this load
	const away = untrack(() => roleRedirect(url.pathname, roleName(session.role)));
	if (away) redirect(307, away);
	const own = await ownAccesses(session, (req) => supportAccess.listRequests(req));
	return { session, support: own !== null, ownAccesses: own ?? [], features: await features };
};
