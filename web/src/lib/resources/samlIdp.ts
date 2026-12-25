import { Code, ConnectError, type Client } from '@connectrpc/connect';
import type { AppService } from '#lib/gen/werbot/v1/app_pb.js';
import { m } from '#lib/paraglide/messages.js';

type Api = Pick<Client<typeof AppService>, 'getSAMLIdP' | 'rotateSAMLKey'>;

/** Makes the next signing key, or, given the certificate the card shows, puts that key to use.
 * When the keys changed meanwhile, reads them again and says why in `refused`. */
export async function rotate(api: Api, promoteCertPem = '') {
	try {
		return { info: await api.rotateSAMLKey({ promote: !!promoteCertPem, nextCertPem: promoteCertPem }), refused: null };
	} catch (e) {
		const { code, rawMessage } = ConnectError.from(e);
		if (code !== Code.FailedPrecondition) throw e;
		const refused = rawMessage.startsWith('no next key') ? m.idp_saml_no_next_key() : m.idp_saml_next_key_changed();
		return { info: await api.getSAMLIdP({}), refused };
	}
}

/** The SHA-256 of a PEM certificate, in the lower-case hex the audit log records. */
export async function fingerprint(pem: string): Promise<string> {
	const der = Uint8Array.from(atob(pem.replace(/-----[^-]+-----|\s/g, '')), (c) => c.charCodeAt(0));
	const sum = new Uint8Array(await crypto.subtle.digest('SHA-256', der));
	return Array.from(sum, (b) => b.toString(16).padStart(2, '0')).join('');
}
