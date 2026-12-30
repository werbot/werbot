import { expect, test } from 'vitest';
import { profileEmail } from './emailchange';

test('profileEmail keeps the current email in the field while a new one waits for its link', () => {
	expect(profileEmail({ user: { email: 'alice@example.com' }, pendingEmail: 'new@example.com' })).toEqual({
		email: 'alice@example.com',
		pending: 'new@example.com'
	});
});

test('profileEmail shows nothing pending without a waiting link', () => {
	expect(profileEmail({ user: { email: 'alice@example.com' }, pendingEmail: '' })).toEqual({ email: 'alice@example.com', pending: '' });
	expect(profileEmail({ pendingEmail: '' })).toEqual({ email: '', pending: '' });
});
