import { expect, test } from 'vitest';
import { Code, ConnectError } from '@connectrpc/connect';
import { m } from '#lib/paraglide/messages.js';
import { refAllowed, refError, refPattern } from './credentialRef.js';

test('refs are refused for server-side credential kinds', () => {
	for (const kind of ['password', 'private_key', 'client_cert', 'api_key', 'headers']) expect(refAllowed(kind), kind).toBe(true);
	for (const kind of ['ssh_ca', 'oauth_client_secret']) expect(refAllowed(kind), kind).toBe(false);
});

test('a ref error names the store problem or keeps the server text', () => {
	expect(refError(new ConnectError('secret store not found: failed precondition', Code.FailedPrecondition))).toBe(m.resources_credential_ref_store());
	expect(refError(new ConnectError('ref: bad mount', Code.InvalidArgument))).toBe('ref: bad mount');
	const other = new ConnectError('x', Code.PermissionDenied);
	expect(refError(other)).toBe(other);
	// the store is there, but the organization changes nothing now
	expect(refError(new ConnectError('organization frozen: failed precondition', Code.FailedPrecondition))).toBe(m.error_org_frozen());
	expect(refError(new ConnectError('organization suspended: failed precondition', Code.FailedPrecondition))).toBe(m.error_org_suspended());
});

test('a ref starts with one of the offered schemes', () => {
	const re = new RegExp(`^(?:${refPattern(['vault://', 'aws://'])})$`, 'v');
	for (const ok of ['vault://main/kv/app#password', 'aws://main/db#password']) expect(re.test(ok), ok).toBe(true);
	for (const bad of ['gcp://main/db#password', 'aws://', 'main/db', ' aws://main/db']) expect(re.test(bad), bad).toBe(false);
});
