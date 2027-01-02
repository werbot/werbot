import { page } from '$app/state';
import { Code, ConnectError } from '@connectrpc/connect';
import { toast } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';
import { getLocale } from '#lib/paraglide/runtime.js';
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

// the answers of the server for an organization that is not active or whose plan is frozen, or that only an instance admin restores, and for one Free organization too many
const orgStates: Partial<Record<string, () => string>> = {
	'organization suspended': m.error_org_suspended,
	'organization blocked': m.error_org_blocked,
	'organization pending deletion': m.error_org_pending_deletion,
	'organization is being purged': m.error_org_purging,
	'organization frozen': m.error_org_frozen,
	// modules answer "license expired" for a frozen plan too, which no new license ends; with another plan the page says its own
	'license expired': () => (page.data.features?.planState === 'frozen' ? m.error_org_frozen() : ''),
	// one text for every reason: the server does not say which it is
	'only an instance admin can restore this organization': m.error_org_restore_admin_only,
	'free organization limit reached: move an organization to a paid plan or delete one': m.error_free_org_limit,
	'organization has child organizations': m.error_org_has_children,
	'plan limit reached: child_organizations: this limit ends after the first payment, which can take up to a day to arrive': m.error_plan_limit_child_organizations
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
	'the access of the member is closed, but the removal is not finished, try again': m.error_member_removal_unfinished,
	'the account has not been deleted, try again later': m.error_account_not_deleted,
	'the account of a support requester is in use, try again later': m.error_support_requester_busy,
	'busy, try again later': m.error_busy,
	'too many calls of this kind at the moment, nothing has changed, try again later': m.error_busy,
	'the right has not been taken away, try again later': m.error_admin_not_removed
};

// refusals of support access, of what a person of support does and of a member who is being removed: the general text of their code says too little
const refusedState: Partial<Record<string, () => string>> = {
	'the removal of the member is not finished: finish it first': m.error_member_removing,
	'request is not pending': m.error_request_not_pending,
	'access is not active': m.error_support_not_active,
	'requester is no longer an instance admin': m.error_support_requester_not_admin,
	'requester needs an enabled membership in an organization of their own that is neither blocked nor being deleted, and no disabled membership in any':
		m.error_support_requester_no_org,
	'requester is no longer an admin of the parent organization': m.error_support_requester_not_parent_admin,
	'already a member of the organization': m.error_support_requester_member,
	'support access is ended with revoke, not here': m.error_support_use_revoke,
	'connection test failed': m.error_support_test_failed,
	'mfa factor required for support access': m.error_support_requester_no_factor,
	'emergency support access is disabled': m.error_support_emergency_disabled,
	'email delivery is not configured': m.error_no_mail_delivery,
	'no enabled owner to notify': m.error_support_no_owner,
	'last instance admin: another one must be able to manage the installation; that takes an enabled membership in an organization that is not being deleted, and there a sign-in with a password or a verified email domain':
		m.error_last_admin,
	'your name contains a web address, change it in your profile to invite people': m.error_invite_name_web_address,
	'the name of the organization contains a web address, so it cannot invite people': m.error_invite_org_web_address,
	'no active owner could sign in after this: an owner needs a password or an enabled identity provider': m.error_no_owner_sign_in,
	'organization already has members': m.error_org_has_members,
	'child organization cannot have children': m.error_org_child_no_children,
	'with a second organization no instance admin could manage the installation: verify the email domain of your organization, or make somebody an instance admin who signs in with a password':
		m.error_org_second,
	'this session is bound to the identity provider of your organization: have the organization verify the domain of your email and sign in again, or sign in with a password and a second factor if the organization allows it':
		m.error_msp_idp_bound
};
const denied: Partial<Record<string, () => string>> = {
	'not allowed for support access': m.error_support_not_allowed,
	'instance admin required': m.error_instance_admin_required,
	'you are no longer an instance admin': m.instance_admins_removed_self,
	// the step-up dialog was closed
	'mfa required': m.error_mfa_required,
	'membership disabled': m.error_member_disabled,
	'the domain is not verified by the organization, verify it or invite the person': m.auth_domain_not_verified,
	'owner or admin role in the parent organization required': m.error_msp_role_required
};
const exists: Partial<Record<string, () => string>> = { 'support request already open': m.error_support_open_request };
const exhausted: Partial<Record<string, () => string>> = {
	'too many support requests': m.error_support_too_many,
	'too many requests for approval, try again in a minute': m.error_too_many_asks
};
// names that the server refuses: blank, too long, or not fit for the letters to strangers that carry them
const badName: Partial<Record<string, () => string>> = {
	'name must be 1 to 128 characters and not blank': m.error_name_length,
	'name contains invisible characters': m.error_name_invisible,
	'name contains a web address': m.error_name_web_address,
	'organization name must be 1 to 128 characters and not blank': m.error_org_name_length,
	'organization name contains invisible characters': m.error_org_name_invisible,
	'organization name contains a web address': m.error_org_name_web_address
};
const missing: Partial<Record<string, () => string>> = {
	'organization not found': m.error_org_gone,
	'quota not set': m.error_quota_not_set
};

// a limit that no MSP sets for its child organizations: the server names it
const notSettable = /^limit not settable: (\w+)$/;

// when an emergency access is possible again: the server names the time in UTC, the reader gets it in their own zone
const again = /^possible again at (\S+): (support access was denied|emergency support access was already used) in the last 24 hours$/;

function emergencyLater(text: string): string {
	const [, at, why] = again.exec(text) ?? [];
	if (!at) return '';
	const params = { time: new Date(at).toLocaleString(getLocale()) };
	return why === 'support access was denied' ? m.error_support_emergency_denied(params) : m.error_support_emergency_used(params);
}

// limits that name the time from which the next call is allowed, in UTC; the reader gets it in their own zone
const limitedUntil = /^(.+), possible again at (\S+)$/;
const limited: Partial<Record<string, (params: { time: string }) => string>> = {
	'too many invitations': m.error_invite_too_many,
	'too many letters to this address': m.error_letters_too_many,
	'too many changes of the email': m.error_email_change_too_many
};

function laterText(text: string): string {
	const [, what, at] = limitedUntil.exec(text) ?? [];
	return (what && limited[what]?.({ time: new Date(at).toLocaleString(getLocale()) })) || '';
}

const precondition = /: failed precondition$/;

export function errorMessage(e: unknown): string {
	const c = ConnectError.from(e);
	const limit = c.code === Code.FailedPrecondition ? planLimitName(c.rawMessage) : null;
	if (limit) return m.error_plan_limit_reached({ limit: limitLabel(limit) });
	const [, unsettable] = notSettable.exec(reason(e, Code.InvalidArgument, /: invalid argument$/)) ?? [];
	if (unsettable) return m.error_quota_not_settable({ limit: limitLabel(unsettable) });
	const exhaustedReason = reason(e, Code.ResourceExhausted, /: too many requests$/);
	const own =
		unavailable[reason(e, Code.Unavailable, /: unavailable$/)] ??
		refusedState[reason(e, Code.FailedPrecondition, precondition)] ??
		denied[reason(e, Code.PermissionDenied, /: permission denied$/)] ??
		exists[reason(e, Code.AlreadyExists, /: already exists$/)] ??
		exhausted[exhaustedReason] ??
		badName[reason(e, Code.InvalidArgument, /: invalid argument$/)] ??
		missing[reason(e, Code.NotFound, /: not found$/)];
	return orgStateText(e) || emergencyLater(reason(e, Code.FailedPrecondition, precondition)) || laterText(exhaustedReason) || (own ?? messages[c.code] ?? m.error_unknown)();
}

/** What the server says when the organization is not active or its plan is frozen; '' for any other error. A page that has its own text for a FailedPrecondition asks here first. */
export function orgStateText(e: unknown): string {
	return orgStates[reason(e, Code.FailedPrecondition, precondition)]?.() ?? '';
}

/** What to say about a recording that did not load: the server's words where it refused support, else that it cannot be loaded. */
export async function recordingError(r?: Response): Promise<string> {
	const refused = r?.status === 403 ? denied[(await r.text()).trim()] : undefined;
	return (refused ?? m.sessions_recording_load_error)();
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
