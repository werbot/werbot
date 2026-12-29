import { redirect } from '@sveltejs/kit';
import type { PageLoad } from './$types';

// an organization that is not blocked, or not any more, has nothing to say here
export const load: PageLoad = async ({ parent }) => {
	if ((await parent()).session.organizationState !== 'blocked') redirect(307, '/');
};
