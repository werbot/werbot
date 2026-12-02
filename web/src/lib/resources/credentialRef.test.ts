import { expect, test } from 'vitest';
import { Code, ConnectError } from '@connectrpc/connect';
import { m } from '#lib/paraglide/messages.js';
import { refAllowed, refError } from './credentialRef.js';

test('refs are refused for server-side credential kinds', () => {
	for (const kind of ['password', 'private_key', 'client_cert', 'api_key', 'headers']) expect(refAllowed(kind), kind).toBe(true);
	for (const kind of ['ssh_ca', 'oauth_client_secret']) expect(refAllowed(kind), kind).toBe(false);
});

test('a ref error names the store problem or keeps the server text', () => {
	expect(refError(new ConnectError('secret store not found: failed precondition', Code.FailedPrecondition))).toBe(m.resources_credential_ref_store());
	expect(refError(new ConnectError('ref: bad mount', Code.InvalidArgument))).toBe('ref: bad mount');
	const other = new ConnectError('x', Code.PermissionDenied);
	expect(refError(other)).toBe(other);
});
