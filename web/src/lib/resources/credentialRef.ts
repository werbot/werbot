import { Code, ConnectError } from '@connectrpc/connect';
import { serverText } from '#lib/errors.js';
import { m } from '#lib/paraglide/messages.js';

/** Credential kinds the server resolves itself: they take a value, never a ref (Ruling G5). */
const SERVER_SIDE_KINDS = ['ssh_ca', 'oauth_client_secret'];

/** A credential of this kind may be a vault:// reference. */
export function refAllowed(kind: string): boolean {
	return !SERVER_SIDE_KINDS.includes(kind);
}

/** A failed ref save: a missing or not offered store gets its own text; a bad ref keeps the server text. */
export function refError(e: unknown): unknown {
	return ConnectError.from(e).code === Code.FailedPrecondition ? m.resources_credential_ref_store() : serverText(e);
}
