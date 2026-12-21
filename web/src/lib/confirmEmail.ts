import { Code, ConnectError } from '@connectrpc/connect';
import { m } from '#lib/paraglide/messages.js';

/** The toast of a refused email confirmation: unknown, expired and spent links answer the same NotFound, so they get one text. */
export function confirmError(e: unknown): unknown {
	return ConnectError.from(e).code === Code.NotFound ? m.profile_email_confirm_invalid() : e;
}
