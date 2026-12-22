import { redirect } from '@sveltejs/kit';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import type { PageLoad } from './$types';

// an owner's and admin's page: the server refuses a member, who sends no request
export const load: PageLoad = async ({ parent }) => {
	const { role } = (await parent()).session;
	if (role !== Role.OWNER && role !== Role.ADMIN) redirect(307, '/');
};
