import { describe, expect, it } from 'vitest';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { canChangeIdentityProviders } from './access.js';

describe('canChangeIdentityProviders', () => {
	it('lets only an owner change identity providers', () => {
		expect(canChangeIdentityProviders(Role.OWNER)).toBe(true);
		expect(canChangeIdentityProviders(Role.ADMIN)).toBe(false);
		expect(canChangeIdentityProviders(Role.MEMBER)).toBe(false);
	});
	it('refuses an unknown role', () => {
		expect(canChangeIdentityProviders(undefined)).toBe(false);
		expect(canChangeIdentityProviders(Role.UNSPECIFIED)).toBe(false);
	});
});
