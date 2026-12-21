import { Code, ConnectError } from '@connectrpc/connect';
import { afterEach, expect, test } from 'vitest';
import { dismissToast, toasts } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';
import { failToast, refusal, serverText } from './errors.js';

afterEach(() => [...toasts].forEach((t) => dismissToast(t.id)));

test('an error object toasts its mapped message', () => {
	failToast(new ConnectError('owner', Code.FailedPrecondition));
	expect(toasts.map((t) => [t.tone, t.text])).toEqual([['alert', m.error_failed_precondition()]]);
});

test('a string toasts as is', () => {
	failToast('Copy failed');
	expect(toasts.map((t) => [t.tone, t.text])).toEqual([['alert', 'Copy failed']]);
});

test('a refusal shows the reason the server gives', () => {
	expect(refusal(new ConnectError('last instance admin: failed precondition', Code.FailedPrecondition))).toBe('Last instance admin');
	expect(refusal(new ConnectError('TXT record not found: _werbot-challenge.a.test: failed precondition', Code.FailedPrecondition))).toBe(
		'TXT record not found: _werbot-challenge.a.test'
	);
	// any other error passes unchanged
	const denied = new ConnectError('nope', Code.PermissionDenied);
	expect(refusal(denied)).toBe(denied);
	// after serverText an invalid argument is its text already
	expect(refusal(serverText(new ConnectError('invalid domain: invalid argument', Code.InvalidArgument)))).toBe('invalid domain: invalid argument');
	const bare = new ConnectError('', Code.FailedPrecondition);
	expect(refusal(bare)).toBe(bare);
});
