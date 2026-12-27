import { redirect } from '@sveltejs/kit';
import { auth } from '#lib/api.js';
import { openSignup } from '#lib/signup.js';
import type { PageLoad } from './$types';

export const load: PageLoad = async () => {
	const { needsSetup, noAccounts, cloud } = await auth.getSetupState({});
	if (needsSetup) redirect(307, '/setup');
	// a promise: the page does not wait for it
	return { noAccounts, signup: openSignup(cloud) };
};
