import { expect, test } from 'vitest';
import { Code, ConnectError } from '@connectrpc/connect';
import { m } from '#lib/paraglide/messages.js';
import { confirmError } from './confirmEmail.js';

test('an unknown, used or expired link gets one text; other errors pass unchanged', () => {
	expect(confirmError(new ConnectError('invalid or expired token: not found', Code.NotFound))).toBe(m.profile_email_confirm_invalid());
	const taken = new ConnectError('email already in use: already exists', Code.AlreadyExists);
	expect(confirmError(taken)).toBe(taken);
});
