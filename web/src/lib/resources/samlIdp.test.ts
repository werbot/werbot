import { Code, ConnectError } from '@connectrpc/connect';
import { expect, test } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { fingerprint, rotate } from './samlIdp.js';

/** An AppService whose rotation answers `answer` and which records the requests. */
function fakeApi(answer: () => unknown) {
	const rotations: unknown[] = [];
	const api = {
		rotateSAMLKey: async (req: unknown) => {
			rotations.push(req);
			return answer();
		},
		getSAMLIdP: async () => ({ nextCertPem: 'read again' })
	};
	return { api: api as unknown as Parameters<typeof rotate>[0], rotations };
}
const refuse = (message: string, code = Code.FailedPrecondition) => () => {
	throw new ConnectError(message, code);
};

test('a promotion names the certificate on the card, a new key names none', async () => {
	const { api, rotations } = fakeApi(() => ({ nextCertPem: '' }));
	expect(await rotate(api, 'next pem')).toEqual({ info: { nextCertPem: '' }, refused: null });
	await rotate(api);
	expect(rotations).toEqual([
		{ promote: true, nextCertPem: 'next pem' },
		{ promote: false, nextCertPem: '' }
	]);
});

test('a refused promotion reads the keys again and says why', async () => {
	for (const [message, text] of [
		['no next key: failed precondition', m.idp_saml_no_next_key()],
		['another next key waits: failed precondition', m.idp_saml_next_key_changed()]
	]) {
		expect(await rotate(fakeApi(refuse(message)).api, 'pem')).toEqual({ info: { nextCertPem: 'read again' }, refused: text });
	}
});

test('any other failure of a rotation is thrown', async () => {
	await expect(rotate(fakeApi(refuse('no', Code.PermissionDenied)).api)).rejects.toThrow('no');
});

test('the fingerprint is the SHA-256 of the certificate bytes, in the hex of the audit log', async () => {
	// SHA-256 of the three bytes "abc"
	const pem = `-----BEGIN CERTIFICATE-----\n${btoa('abc')}\n-----END CERTIFICATE-----\n`;
	expect(await fingerprint(pem)).toBe('ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
});
