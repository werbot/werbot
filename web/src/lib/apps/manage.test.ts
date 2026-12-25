import { expect, test } from 'vitest';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { managesApps } from './manage.js';

test('owners and admins set up applications, support does not', () => {
	const roles = [Role.OWNER, Role.ADMIN, Role.MEMBER, undefined];
	expect(roles.map((r) => managesApps(r, false))).toEqual([true, true, false, false]);
	expect(roles.map((r) => managesApps(r, true))).toEqual([false, false, false, false]);
});
