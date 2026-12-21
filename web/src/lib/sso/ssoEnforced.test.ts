import { expect, test } from 'vitest';
import { Code, ConnectError } from '@connectrpc/connect';
import { m } from '#lib/paraglide/messages.js';
import { enforceError } from './ssoEnforced.js';

test('turning sso on without a provider says to add one; other refusals keep their reason', () => {
	const noIdP = new ConnectError('sso_enforced requires an enabled identity provider: failed precondition', Code.FailedPrecondition);
	expect(enforceError(noIdP)).toBe(m.settings_sso_enforced_no_provider());
	expect(enforceError(new ConnectError('something else: failed precondition', Code.FailedPrecondition))).toBe('Something else');
	const denied = new ConnectError('nope', Code.PermissionDenied);
	expect(enforceError(denied)).toBe(denied);
});
