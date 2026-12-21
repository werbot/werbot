import { afterEach, expect, test, vi } from 'vitest';
import { Code, ConnectError } from '@connectrpc/connect';
import { dismissToast, toasts } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';
import { createCredential, failPasskey, getAssertion } from './webauthn.js';

const bytes = (v: unknown) => new TextEncoder().encode(JSON.stringify(v));
const json = (b: Uint8Array) => JSON.parse(new TextDecoder().decode(b));

afterEach(() => vi.unstubAllGlobals());

function stub(result: unknown) {
	vi.stubGlobal('PublicKeyCredential', {
		parseCreationOptionsFromJSON: (o: unknown) => ({ parsedCreation: o }),
		parseRequestOptionsFromJSON: (o: unknown) => ({ parsedRequest: o })
	});
	const seen: unknown[] = [];
	const creds = {
		create: async (o: unknown) => (seen.push(o), result),
		get: async (o: unknown) => (seen.push(o), result)
	} as unknown as CredentialsContainer;
	return { seen, creds };
}

test('createCredential passes the parsed publicKey and returns the credential JSON as bytes', async () => {
	const { seen, creds } = stub({ toJSON: () => ({ id: 'abc', type: 'public-key' }) });
	const out = await createCredential(bytes({ publicKey: { challenge: 'c' } }), creds);
	expect(seen).toEqual([{ publicKey: { parsedCreation: { challenge: 'c' } } }]);
	expect(json(out)).toEqual({ id: 'abc', type: 'public-key' });
});

test('getAssertion passes the parsed request options', async () => {
	const { seen, creds } = stub({ toJSON: () => ({ id: 'xyz' }) });
	const out = await getAssertion(bytes({ publicKey: { challenge: 'r' } }), creds);
	expect(seen).toEqual([{ publicKey: { parsedRequest: { challenge: 'r' } } }]);
	expect(json(out)).toEqual({ id: 'xyz' });
});

test('a dismissed prompt (no credential) is an error', async () => {
	const { creds } = stub(null);
	await expect(getAssertion(bytes({ publicKey: {} }), creds)).rejects.toThrow();
});

test('a passkey refusal shows the server reason, a browser error the passkey text', () => {
	failPasskey(new ConnectError('this sign-in cannot change an account shared with another organization: failed precondition', Code.FailedPrecondition));
	failPasskey(new DOMException('cancelled', 'NotAllowedError'));
	expect(toasts.map((t) => t.text)).toEqual(['This sign-in cannot change an account shared with another organization', m.mfa_passkey_failed()]);
	[...toasts].forEach((t) => dismissToast(t.id));
});
