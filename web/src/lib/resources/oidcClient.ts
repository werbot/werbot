import { Code, ConnectError, type Client } from '@connectrpc/connect';
import { serverText } from '#lib/errors.js';
import type { AppService } from '#lib/gen/werbot/v1/app_pb.js';
import { m } from '#lib/paraglide/messages.js';

type Api = Pick<Client<typeof AppService>, 'getOIDCClient' | 'setOIDCClient'>;

/** A save of the OIDC client card: always the full list, one address per line of the text area.
 * null when there is none: an empty list would reset the addresses to the default. */
export function saveRequest(resourceId: string, text: string, pkce: boolean) {
	const redirectUris = text
		.split('\n')
		.map((line) => line.trim())
		.filter(Boolean);
	return redirectUris.length ? { resourceId, redirectUris, pkce } : null;
}

/** The application's client; null while it has none (NotFound). */
export async function readClient(api: Api, resourceId: string) {
	try {
		return (await api.getOIDCClient({ resourceId })).client ?? null;
	} catch (e) {
		if (ConnectError.from(e).code === Code.NotFound) return null;
		throw e;
	}
}

/** A create or save. secret is set whenever the server made a client, also by a save of one deleted meanwhile. */
export async function putClient(api: Api, input: Parameters<Api['setOIDCClient']>[0]) {
	const res = await api.setOIDCClient(input);
	return { client: res.client ?? null, secret: res.clientSecret };
}

/** Creates a client unless there is one by now: a create over it would reset its addresses. */
export async function createClient(api: Api, resourceId: string) {
	const existing = await readClient(api, resourceId);
	if (existing) return { client: existing, secret: '', existed: true };
	return { ...(await putClient(api, { resourceId, redirectUris: [] })), existed: false };
}

/** What a failed client call toasts: the server refuses one as a failed precondition when the application has no apps domain. */
export function clientError(e: unknown): unknown {
	return ConnectError.from(e).code === Code.FailedPrecondition ? m.idp_oidc_no_domain() : serverText(e);
}

/** Why the sign-in to an application cannot be finished, only started anew from the application; null when a retry can help. */
export function finalRefusal(e: unknown): string | null {
	const code = ConnectError.from(e).code;
	if (code === Code.NotFound) return m.apps_authorize_expired();
	return code === Code.FailedPrecondition ? m.apps_authorize_address() : null;
}
