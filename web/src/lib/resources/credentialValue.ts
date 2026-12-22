import { m } from '#lib/paraglide/messages.js';

const kinds: Record<string, () => string> = {
	password: m.cred_kind_password,
	private_key: m.cred_kind_private_key,
	client_cert: m.cred_kind_client_cert,
	api_key: m.cred_kind_api_key,
	headers: m.cred_kind_headers,
	oauth_client_secret: m.cred_kind_oauth_client_secret,
	ssh_ca: m.cred_kind_ssh_ca,
	basic: m.cred_kind_basic,
	cookie: m.cred_kind_cookie,
	kubeconfig: m.cred_kind_kubeconfig
};

/** Display name of a credential kind; an unknown one shows its raw name. */
export const kindLabel = (kind: string): string => kinds[kind]?.() ?? kind;

/** The bytes a credential save sends: ssh_ca none, basic the JSON object the server parses, any other kind the text as typed. */
export function credentialBytes(kind: string, value: string, username = ''): Uint8Array {
	if (kind === 'ssh_ca') return new Uint8Array();
	return new TextEncoder().encode(kind === 'basic' ? JSON.stringify({ username, password: value }) : value);
}
