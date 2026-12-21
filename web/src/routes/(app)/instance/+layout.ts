import { redirect } from '@sveltejs/kit';
import type { LayoutLoad } from './$types';

// the instance pages are an instance admin's; the server refuses everyone else anyway
export const load: LayoutLoad = async ({ parent }) => {
	if (!(await parent()).session.instanceAdmin) redirect(307, '/');
};
