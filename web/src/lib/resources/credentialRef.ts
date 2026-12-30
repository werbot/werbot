import { Code, ConnectError } from '@connectrpc/connect';
import { orgStateText, serverText } from '#lib/errors.js';
import { m } from '#lib/paraglide/messages.js';

/** Credential kinds the server resolves itself: they take a value, never a ref (Ruling G5). */
const SERVER_SIDE_KINDS = ['ssh_ca', 'oauth_client_secret'];

/** A credential of this kind may be a secret store reference. */
export function refAllowed(kind: string): boolean {
	return !SERVER_SIDE_KINDS.includes(kind);
}

/** The HTML pattern of a ref: one of the prefixes (refSchemes) and a rest. */
export function refPattern(prefixes: string[]): string {
	return `(?:${prefixes.map((p) => p.replace(/[^a-z0-9]/g, '')).join('|')})://.+`;
}

/** A failed ref save: a missing or not offered store gets its own text; a bad ref keeps the server text. */
export function refError(e: unknown): unknown {
	return orgStateText(e) || (ConnectError.from(e).code === Code.FailedPrecondition ? m.resources_credential_ref_store() : serverText(e));
}
