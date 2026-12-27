import { beforeEach, expect, test, vi } from 'vitest';
import { openSignup } from './signup.js';

const signupLink = vi.hoisted(() => vi.fn());
vi.mock('#lib/ext/signup.js', () => ({ signupLink }));

beforeEach(() => {
	signupLink.mockReset(); // not returned: vitest would call it as a clean-up
});

test('an own installation asks nothing', () => {
	expect(openSignup(false)).toBeNull();
	expect(signupLink).not.toHaveBeenCalled();
});

test('a cloud shows the link while the sign-up is open', async () => {
	const link = { href: '/signup', text: 'Create an account' };
	signupLink.mockResolvedValueOnce(link).mockResolvedValueOnce(null);
	await expect(openSignup(true)).resolves.toEqual(link);
	await expect(openSignup(true)).resolves.toBeNull();
});

test('a refused or failed answer is no link and no error', async () => {
	signupLink.mockRejectedValue(new Error('refused'));
	await expect(openSignup(true)).resolves.toBeNull();
});
