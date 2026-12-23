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
	// after serverText an invalid argument is its reason already
	expect(refusal(serverText(new ConnectError('invalid domain: invalid argument', Code.InvalidArgument)))).toBe('invalid domain');
	const bare = new ConnectError('', Code.FailedPrecondition);
	expect(refusal(bare)).toBe(bare);
});

test('an invalid argument shows the text the server gives, without the code', () => {
	expect(serverText(new ConnectError('invalid domain: invalid argument', Code.InvalidArgument))).toBe('invalid domain');
	// a reason the server gives with a position keeps it
	expect(serverText(new ConnectError('policy: line 2: unexpected token', Code.InvalidArgument))).toBe('policy: line 2: unexpected token');
	// only the trailing code goes
	expect(serverText(new ConnectError('invalid argument count: invalid argument', Code.InvalidArgument))).toBe('invalid argument count');
	expect(serverText(new ConnectError('field x: invalid argument in path', Code.InvalidArgument))).toBe('field x: invalid argument in path');
	const other = new ConnectError('nope', Code.NotFound);
	expect(serverText(other)).toBe(other);
	const bare = new ConnectError('', Code.InvalidArgument);
	expect(serverText(bare)).toBe(bare);
});

test('a plan limit refusal says which limit, also through refusal', () => {
	const full = new ConnectError('plan limit reached: gateway_pools', Code.FailedPrecondition);
	expect(refusal(full)).toBe(full);
	failToast(full);
	failToast(new ConnectError('plan limit reached: of_a_newer_server', Code.FailedPrecondition));
	failToast(new ConnectError('plan limit reached: gateway_pools', Code.Internal));
	expect(toasts.map((t) => t.text)).toEqual(['Plan limit reached: Gateway pools.', 'Plan limit reached: of_a_newer_server.', m.error_unknown()]);
});

test('the state of the organization has its own text, also through refusal', () => {
	const answers: [string, string][] = [
		['organization suspended', m.error_org_suspended()],
		['organization pending deletion', m.error_org_pending_deletion()],
		['organization is being purged', m.error_org_purging()],
		['organization frozen', m.error_org_frozen()]
	];
	for (const [text] of answers) failToast(refusal(new ConnectError(`${text}: failed precondition`, Code.FailedPrecondition)));
	expect(toasts.map((t) => t.text)).toEqual(answers.map(([, shown]) => shown));
	// other reasons and other codes keep their texts
	expect(refusal(new ConnectError('organization is active: failed precondition', Code.FailedPrecondition))).toBe('Organization is active');
	failToast(new ConnectError('organization suspended', Code.PermissionDenied));
	expect(toasts.at(-1)?.text).toBe(m.error_permission_denied());
});
