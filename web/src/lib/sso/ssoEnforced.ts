import { ConnectError } from '@connectrpc/connect';
import { refusal } from '#lib/errors.js';
import { m } from '#lib/paraglide/messages.js';

/** The toast of a refused sso_enforced change: no enabled provider says what to do; any other refusal shows its reason. */
export function enforceError(e: unknown): unknown {
	return ConnectError.from(e).rawMessage.startsWith('sso_enforced requires an enabled identity provider') ? m.settings_sso_enforced_no_provider() : refusal(e);
}
