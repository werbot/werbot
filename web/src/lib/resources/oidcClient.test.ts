import { Code, ConnectError } from '@connectrpc/connect';
import { expect, test } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { clientError, createClient, finalRefusal, putClient, readClient, saveRequest } from './oidcClient.js';

/** An AppService whose read answers `get` and which records every set. */
function fakeApi(get: () => unknown, secret = 'new-secret') {
	const sets: unknown[] = [];
	const api = {
		getOIDCClient: async () => get(),
		setOIDCClient: async (req: unknown) => {
			sets.push(req);
			return { client: { clientId: 'made' }, clientSecret: secret };
		}
	};
	return { api: api as unknown as Parameters<typeof readClient>[0], sets };
}
const fail = (code: Code) => () => {
	throw new ConnectError('refused', code);
};
const stored = () => ({ client: { clientId: 'stored' } });

test('a save sends the full list of redirect URIs, one per line, and the PKCE rule', () => {
	expect(saveRequest('r', ' https://a.example.test/cb \r\n\nhttps://a.example.test/other\n', false)).toEqual({
		resourceId: 'r',
		redirectUris: ['https://a.example.test/cb', 'https://a.example.test/other'],
		pkce: false
	});
});

test('there is nothing to save without an address: an empty list resets the client to the default', () => {
	expect(saveRequest('r', 'https://a.example.test/', true)).not.toBeNull();
	expect(saveRequest('r', '', true)).toBeNull();
	expect(saveRequest('r', ' \n \n', true)).toBeNull();
});

test('only NotFound says the application has no client', async () => {
	expect(await readClient(fakeApi(stored).api, 'r')).toEqual({ clientId: 'stored' });
	expect(await readClient(fakeApi(fail(Code.NotFound)).api, 'r')).toBeNull();
	await expect(readClient(fakeApi(fail(Code.PermissionDenied)).api, 'r')).rejects.toThrow('refused');
});

test('create makes a client with the default address only while there is none', async () => {
	const none = fakeApi(fail(Code.NotFound));
	expect(await createClient(none.api, 'r')).toEqual({ client: { clientId: 'made' }, secret: 'new-secret', existed: false });
	expect(none.sets).toEqual([{ resourceId: 'r', redirectUris: [] }]);
});

test('create shows a client made meanwhile and changes nothing', async () => {
	const taken = fakeApi(stored);
	expect(await createClient(taken.api, 'r')).toEqual({ client: { clientId: 'stored' }, secret: '', existed: true });
	expect(taken.sets).toEqual([]);
});

test('create stops when the client cannot be read', async () => {
	const down = fakeApi(fail(Code.Unavailable));
	await expect(createClient(down.api, 'r')).rejects.toThrow('refused');
	expect(down.sets).toEqual([]);
});

test('a save hands on the secret of a client the server made anew', async () => {
	const input = saveRequest('r', 'https://a.example.test/cb', true)!;
	expect((await putClient(fakeApi(stored).api, input)).secret).toBe('new-secret');
	expect((await putClient(fakeApi(stored, '').api, input)).secret).toBe('');
});

test('a failed precondition names the missing apps domain', () => {
	expect(clientError(new ConnectError('apps domain is not configured', Code.FailedPrecondition))).toBe(m.idp_oidc_no_domain());
	expect(clientError(new ConnectError('redirect_uri must start with x/', Code.InvalidArgument))).toBe('redirect_uri must start with x/');
	const other = new ConnectError('no', Code.PermissionDenied);
	expect(clientError(other)).toBe(other);
});

test('an expired sign-in or a changed address is final, any other failure may be retried', () => {
	expect(finalRefusal(new ConnectError('no', Code.NotFound))).toBe(m.apps_authorize_expired());
	expect(finalRefusal(new ConnectError('no', Code.FailedPrecondition))).toBe(m.apps_authorize_address());
	expect(finalRefusal(new ConnectError('no', Code.Unavailable))).toBeNull();
	expect(finalRefusal(new Error('network'))).toBeNull();
});
