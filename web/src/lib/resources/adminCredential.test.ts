import { expect, test } from 'vitest';
import { ADMIN_USERNAME_PATTERN, adminShown } from './adminCredential';

test('the admin block needs dynamic db users or rotation and a password type', () => {
	const pw = ['password', 'client_cert'];
	expect(adminShown({ features: [] }, pw)).toBe(false);
	expect(adminShown({ features: ['sso', 'secret_stores'] }, pw)).toBe(false);
	expect(adminShown({ features: ['dynamic_db_users'] }, pw)).toBe(true);
	expect(adminShown({ features: ['rotation'] }, pw)).toBe(true);
	expect(adminShown({ features: ['rotation'] }, ['api_key'])).toBe(false);
});

test('the username pattern matches the server rule', () => {
	const re = new RegExp(`^(?:${ADMIN_USERNAME_PATTERN})$`, 'v');
	for (const ok of ['wb_admin', 'wb.admin@x$-1', '_a', 'a'.repeat(128)]) expect(re.test(ok), ok).toBe(true);
	for (const bad of ['', 'a b', '-admin', '.a', 'a'.repeat(129), 'a;b']) expect(re.test(bad), bad).toBe(false);
});
