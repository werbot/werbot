import { page } from '$app/state';
import { Code, ConnectError } from '@connectrpc/connect';
import { toast } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';
import { limitLabel, planLimitName } from '#lib/limits.js';

// One error-feedback rule for the whole app:
// - every server error (an action, a load, a public auth form) → failToast(e): a toast, no alert banner;
//   a modal or drawer stays open after a failed action so the user can retry;
// - a failed load also swaps its content area for <LoadFailed onretry={…} />, a neutral empty state
//   with a Retry button, so the page does not go blank; a successful reload brings the content back;
// - client-side validation of one field → that field's error text (FormField `error`);
// - informational banners (recording state, resource health, DB-IP credit, hints) are not errors.

const messages: Partial<Record<Code, () => string>> = {
	[Code.InvalidArgument]: m.error_invalid_argument,
	[Code.Unauthenticated]: m.error_unauthenticated,
	[Code.PermissionDenied]: m.error_permission_denied,
	[Code.NotFound]: m.error_not_found,
	[Code.AlreadyExists]: m.error_already_exists,
	[Code.FailedPrecondition]: m.error_failed_precondition,
	[Code.ResourceExhausted]: m.error_resource_exhausted,
	[Code.Unavailable]: m.error_unavailable
};

// the answers of the server for an organization that is not active or whose plan is frozen, or that only an instance admin restores
const orgStates: Partial<Record<string, () => string>> = {
	'organization suspended': m.error_org_suspended,
	'organization pending deletion': m.error_org_pending_deletion,
	'organization is being purged': m.error_org_purging,
	'organization frozen': m.error_org_frozen,
	// modules answer "license expired" for a frozen plan too, which no new license ends; with another plan the page says its own
	'license expired': () => (page.data.features?.planState === 'frozen' ? m.error_org_frozen() : ''),
	// one text for every reason: the server does not say which it is
	'only an instance admin can restore this organization': m.error_org_restore_admin_only
};

// Unavailable answers that the general text would be untrue of: another try may not cure them, or the page must say what has
// not happened. A network error is Unavailable too, so they are known by their text
const unavailable: Partial<Record<string, () => string>> = {
	'the legal holds cannot be read, try again later': m.error_holds_unread,
	'the retention of the recordings cannot be read, try again later': m.error_retention_unread,
	'organization is being changed, try again later': m.error_org_busy,
	'the organization has not been changed, try again later': m.error_org_not_changed,
	'the organization has not been deleted, try again later': m.error_org_not_deleted,
	'the member has not been removed, try again later': m.error_member_not_removed,
	'the account has not been deleted, try again later': m.error_account_not_deleted
};

const precondition = /: failed precondition$/;

export function errorMessage(e: unknown): string {
	const c = ConnectError.from(e);
	const limit = c.code === Code.FailedPrecondition ? planLimitName(c.rawMessage) : null;
	if (limit) return m.error_plan_limit_reached({ limit: limitLabel(limit) });
	return orgStateText(e) || unavailable[reason(e, Code.Unavailable, /: unavailable$/)]?.() || (messages[c.code] ?? m.error_unknown)();
}

/** What the server says when the organization is not active or its plan is frozen; '' for any other error. A page that has its own text for a FailedPrecondition asks here first. */
export function orgStateText(e: unknown): string {
	return orgStates[reason(e, Code.FailedPrecondition, precondition)]?.() ?? '';
}

/** Toasts a server error: an error object goes through errorMessage, a string shows as is. */
export function failToast(e: unknown): void {
	toast({ tone: 'alert', text: typeof e === 'string' ? e : errorMessage(e) });
}

// the text the server gives for an error of code, without the ": <code>" its sentinel appends; '' when it gives none
function reason(e: unknown, code: Code, suffix: RegExp): string {
	const c = ConnectError.from(e);
	return c.code === code ? c.rawMessage.replace(suffix, '') : '';
}

/** An InvalidArgument error shows the text the server gives (for example a glob or a Cedar position), without the ": invalid argument" suffix; any other error passes unchanged to failToast. */
export function serverText(e: unknown): unknown {
	return reason(e, Code.InvalidArgument, /: invalid argument$/) || e;
}

/** A FailedPrecondition error shows the reason the server gives ("last instance admin"), first letter upper case; a plan limit, the state of the organization and any other error pass unchanged to failToast. */
export function refusal(e: unknown): unknown {
	const text = reason(e, Code.FailedPrecondition, precondition);
	return text && !planLimitName(text) && !orgStateText(e) ? text[0].toUpperCase() + text.slice(1) : e;
}
