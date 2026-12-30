import { redirect } from '@sveltejs/kit';
import type { LayoutLoad } from './$types';

// the instance pages are an instance admin's, not of a session of support; the server refuses everyone else anyway
export const load: LayoutLoad = async ({ parent }) => {
	const { session, support } = await parent();
	if (!session.instanceAdmin || support) redirect(307, '/');
};
