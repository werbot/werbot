import { Code, ConnectError } from '@connectrpc/connect';
import { afterEach, expect, test, vi } from 'vitest';
import { dismissToast, toasts } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';
import { limitLabel } from '#lib/limits.js';
import { errorMessage, failToast, orgStateText, recordingError, refusal, serverText } from './errors.js';

const data = vi.hoisted(() => ({ features: { planState: '' } }));
vi.mock('$app/state', () => ({ page: { data } }));

// ICU versions differ in the kind of space before AM and PM
const plain = (text: string) => text.replace(/\s/g, ' ');

afterEach(() => {
	[...toasts].forEach((t) => dismissToast(t.id));
	vi.unstubAllEnvs();
});

test('an error object toasts its mapped message', () => {
	failToast(new ConnectError('owner', Code.FailedPrecondition));
	expect(toasts.map((t) => [t.tone, t.text])).toEqual([['alert', m.error_failed_precondition()]]);
});

test('a string toasts as is', () => {
	failToast('Copy failed');
	expect(toasts.map((t) => [t.tone, t.text])).toEqual([['alert', 'Copy failed']]);
});

test('a refusal shows the reason the server gives', () => {
	expect(refusal(new ConnectError('last instance admin: failed precondition', Code.FailedPrecondition))).toBe('Last instance admin');
	expect(refusal(new ConnectError('TXT record not found: _werbot-challenge.a.test: failed precondition', Code.FailedPrecondition))).toBe(
		'TXT record not found: _werbot-challenge.a.test'
	);
	// any other error passes unchanged
	const denied = new ConnectError('nope', Code.PermissionDenied);
	expect(refusal(denied)).toBe(denied);
	// after serverText an invalid argument is its reason already
	expect(refusal(serverText(new ConnectError('invalid domain: invalid argument', Code.InvalidArgument)))).toBe('invalid domain');
	const bare = new ConnectError('', Code.FailedPrecondition);
	expect(refusal(bare)).toBe(bare);
});

test('an invalid argument shows the text the server gives, without the code', () => {
	expect(serverText(new ConnectError('invalid domain: invalid argument', Code.InvalidArgument))).toBe('invalid domain');
	// a reason the server gives with a position keeps it
	expect(serverText(new ConnectError('policy: line 2: unexpected token', Code.InvalidArgument))).toBe('policy: line 2: unexpected token');
	// only the trailing code goes
	expect(serverText(new ConnectError('invalid argument count: invalid argument', Code.InvalidArgument))).toBe('invalid argument count');
	expect(serverText(new ConnectError('field x: invalid argument in path', Code.InvalidArgument))).toBe('field x: invalid argument in path');
	const other = new ConnectError('nope', Code.NotFound);
	expect(serverText(other)).toBe(other);
	const bare = new ConnectError('', Code.InvalidArgument);
	expect(serverText(bare)).toBe(bare);
});

test('a plan limit refusal says which limit, also through refusal', () => {
	const full = new ConnectError('plan limit reached: gateway_pools', Code.FailedPrecondition);
	expect(refusal(full)).toBe(full);
	failToast(full);
	failToast(new ConnectError('plan limit reached: of_a_newer_server', Code.FailedPrecondition));
	failToast(new ConnectError('plan limit reached: gateway_pools', Code.Internal));
	expect(toasts.map((t) => t.text)).toEqual(['Plan limit reached: Gateway pools.', 'Plan limit reached: of_a_newer_server.', m.error_unknown()]);
});

test('the state of the organization has its own text, also through refusal', () => {
	const answers: [string, string][] = [
		['organization suspended', m.error_org_suspended()],
		['organization blocked', m.error_org_blocked()],
		['organization pending deletion', m.error_org_pending_deletion()],
		['organization is being purged', m.error_org_purging()],
		['organization frozen', m.error_org_frozen()]
	];
	for (const [text] of answers) failToast(refusal(new ConnectError(`${text}: failed precondition`, Code.FailedPrecondition)));
	expect(toasts.map((t) => t.text)).toEqual(answers.map(([, shown]) => shown));
	// other reasons and other codes keep their texts
	expect(refusal(new ConnectError('organization is active: failed precondition', Code.FailedPrecondition))).toBe('Organization is active');
	failToast(new ConnectError('organization suspended', Code.PermissionDenied));
	expect(toasts.at(-1)?.text).toBe(m.error_permission_denied());
});

test('the last sign-in of the owners has its own text, from the core and from a module', () => {
	const text = 'no active owner could sign in after this: an owner needs a password or an enabled identity provider';
	for (const said of [`${text}: failed precondition`, text]) expect(errorMessage(new ConnectError(said, Code.FailedPrecondition))).toBe(m.error_no_owner_sign_in());
});

test('a refused Free organization says what to do about the limit, at a creation and at a restore', () => {
	const refused = new ConnectError('free organization limit reached: move an organization to a paid plan or delete one: failed precondition', Code.FailedPrecondition);
	expect(errorMessage(refused)).toBe(m.error_free_org_limit());
	failToast(refusal(refused));
	expect(toasts.map((t) => t.text)).toEqual([m.error_free_org_limit()]);
});

test('a refused restore says who can restore, whatever the reason', () => {
	const refused = new ConnectError('only an instance admin can restore this organization: failed precondition', Code.FailedPrecondition);
	failToast(refusal(refused));
	expect(toasts.map((t) => t.text)).toEqual([m.error_org_restore_admin_only()]);
});

test('an answer that a retry may not cure says what is wrong, a network error stays general', () => {
	const texts: [string, string][] = [
		['the legal holds cannot be read, try again later', m.error_holds_unread()],
		['the retention of the recordings cannot be read, try again later', m.error_retention_unread()],
		['organization is being changed, try again later', m.error_org_busy()],
		['the organization has not been changed, try again later', m.error_org_not_changed()],
		['the organization has not been deleted, try again later', m.error_org_not_deleted()],
		['the member has not been removed, try again later', m.error_member_not_removed()],
		['the access of the member is closed, but the removal is not finished, try again', m.error_member_removal_unfinished()],
		['the account has not been deleted, try again later', m.error_account_not_deleted()]
	];
	for (const [text] of texts) failToast(refusal(new ConnectError(`${text}: unavailable`, Code.Unavailable)));
	failToast(new ConnectError('fetch failed', Code.Unavailable));
	expect(toasts.map((t) => t.text)).toEqual([...texts.map(([, shown]) => shown), m.error_unavailable()]);
});

test('a frozen plan is never called an expired license', () => {
	const refused = new ConnectError('license expired', Code.FailedPrecondition);
	// an own installation whose license ran out keeps what the pages say of it
	expect(orgStateText(refused)).toBe('');
	data.features.planState = 'frozen';
	expect(errorMessage(refused)).toBe(m.error_org_frozen());
	expect(refusal(refused)).toBe(refused);
	data.features.planState = '';
});

test('the refusals of support access have their own words', () => {
	const said: [string, Code, () => string][] = [
		['not allowed for support access', Code.PermissionDenied, m.error_support_not_allowed],
		['request is not pending: failed precondition', Code.FailedPrecondition, m.error_request_not_pending],
		['access is not active: failed precondition', Code.FailedPrecondition, m.error_support_not_active],
		['requester is no longer an instance admin: failed precondition', Code.FailedPrecondition, m.error_support_requester_not_admin],
		[
			'requester needs an enabled membership in an organization of their own that is neither blocked nor being deleted, and no disabled membership in any: failed precondition',
			Code.FailedPrecondition,
			m.error_support_requester_no_org
		],
		['already a member of the organization: failed precondition', Code.FailedPrecondition, m.error_support_requester_member],
		['support access is ended with revoke, not here: failed precondition', Code.FailedPrecondition, m.error_support_use_revoke],
		['connection test failed', Code.FailedPrecondition, m.error_support_test_failed],
		['mfa factor required for support access: failed precondition', Code.FailedPrecondition, m.error_support_requester_no_factor],
		['busy, try again later', Code.Unavailable, m.error_busy],
		['too many calls of this kind at the moment, nothing has changed, try again later', Code.Unavailable, m.error_busy],
		['the account of a support requester is in use, try again later: unavailable', Code.Unavailable, m.error_support_requester_busy]
	];
	for (const [raw, code, text] of said) expect(errorMessage(new ConnectError(raw, code)), raw).toBe(text());
	// the same words under another code are not these refusals
	expect(errorMessage(new ConnectError('not allowed for support access', Code.FailedPrecondition))).toBe(m.error_failed_precondition());
	expect(errorMessage(new ConnectError('owner role required: permission denied', Code.PermissionDenied))).toBe(m.error_permission_denied());
});

test('a member who is being removed is not reactivated, and the answer says what to do', () => {
	const refused = 'the removal of the member is not finished: finish it first: failed precondition';
	expect(errorMessage(new ConnectError(refused, Code.FailedPrecondition))).toBe(m.error_member_removing());
	expect(errorMessage(new ConnectError(refused, Code.Unavailable))).toBe(m.error_unavailable());
});

test('a recording that does not load says why, where the server refused it to support', async () => {
	const answer = (body: string, status: number) => new Response(body, { status });
	expect(await recordingError(answer('not allowed for support access\n', 403))).toBe(m.error_support_not_allowed());
	for (const other of [answer('forbidden\n', 403), answer('not allowed for support access\n', 500), answer('', 404), undefined]) {
		expect(await recordingError(other)).toBe(m.sessions_recording_load_error());
	}
});

test('a refused emergency access says when the next one is possible, in the reader\'s own time', () => {
	const at = '2026-12-25T10:00:01Z';
	vi.stubEnv('TZ', 'Asia/Tokyo');
	const time = 'Dec 25, 2026, 7:00:01 PM';
	const refused = (why: string) => plain(errorMessage(new ConnectError(`possible again at ${at}: ${why} in the last 24 hours: failed precondition`, Code.FailedPrecondition)));
	expect(refused('emergency support access was already used')).toBe(m.error_support_emergency_used({ time }));
	expect(refused('support access was denied')).toBe(m.error_support_emergency_denied({ time }));
});

test('too many requests for approval say when to try again', () => {
	const refused = new ConnectError('too many requests for approval, try again in a minute: too many requests', Code.ResourceExhausted);
	expect(errorMessage(refused)).toBe('Too many requests for approval. Try again in a minute.');
});

test('every refusal of a support request has its own words', () => {
	const cases: [Code, string, () => string][] = [
		[Code.PermissionDenied, 'instance admin required: permission denied', m.error_instance_admin_required],
		[Code.PermissionDenied, 'mfa required', m.error_mfa_required],
		[Code.PermissionDenied, 'membership disabled: permission denied', m.error_member_disabled],
		[Code.NotFound, 'organization not found: not found', m.error_org_gone],
		[Code.AlreadyExists, 'support request already open: already exists', m.error_support_open_request],
		[Code.ResourceExhausted, 'too many support requests: too many requests', m.error_support_too_many],
		[Code.FailedPrecondition, 'mfa factor required for support access: failed precondition', m.error_support_requester_no_factor],
		[Code.FailedPrecondition, 'emergency support access is disabled: failed precondition', m.error_support_emergency_disabled],
		[Code.FailedPrecondition, 'email delivery is not configured: failed precondition', m.error_no_mail_delivery],
		[Code.FailedPrecondition, 'no enabled owner to notify: failed precondition', m.error_support_no_owner]
	];
	expect(cases.map(([code, text]) => errorMessage(new ConnectError(text, code)))).toEqual(cases.map(([, , words]) => words()));
});

test('a limit that names a time shows it in the zone of the reader', () => {
	const at = '2026-12-26T10:00:01Z';
	vi.stubEnv('TZ', 'Asia/Tokyo');
	const time = 'Dec 26, 2026, 7:00:01 PM';
	const shown = (text: string, code = Code.ResourceExhausted) => plain(errorMessage(new ConnectError(`${text}: too many requests`, code)));
	expect(shown(`too many invitations, possible again at ${at}`)).toBe(m.error_invite_too_many({ time }));
	expect(shown(`too many letters to this address, possible again at ${at}`)).toBe(m.error_letters_too_many({ time }));
	expect(shown(`too many changes of the email, possible again at ${at}`)).toBe(m.error_email_change_too_many({ time }));
	expect(shown(`too many of something, possible again at ${at}`)).toBe(m.error_resource_exhausted());
	expect(shown(`too many invitations, possible again at ${at}`, Code.Unavailable)).toBe(m.error_unavailable());
});

test('a refused name says what is wrong with it', () => {
	const texts: [Code, string, string][] = [
		[Code.InvalidArgument, 'name must be 1 to 128 characters and not blank: invalid argument', m.error_name_length()],
		[Code.InvalidArgument, 'name contains invisible characters: invalid argument', m.error_name_invisible()],
		[Code.InvalidArgument, 'name contains a web address: invalid argument', m.error_name_web_address()],
		[Code.InvalidArgument, 'organization name must be 1 to 128 characters and not blank: invalid argument', m.error_org_name_length()],
		[Code.InvalidArgument, 'organization name contains invisible characters: invalid argument', m.error_org_name_invisible()],
		[Code.InvalidArgument, 'organization name contains a web address: invalid argument', m.error_org_name_web_address()],
		[Code.FailedPrecondition, 'your name contains a web address, change it in your profile to invite people: failed precondition', m.error_invite_name_web_address()],
		[Code.FailedPrecondition, 'the name of the organization contains a web address, so it cannot invite people: failed precondition', m.error_invite_org_web_address()]
	];
	for (const [code, said, shown] of texts) expect(errorMessage(new ConnectError(said, code))).toBe(shown);
	expect(errorMessage(new ConnectError('something else: invalid argument', Code.InvalidArgument))).toBe(m.error_invalid_argument());
});

test('the refusal of a new person outside the verified domains says what helps', () => {
	const e = new ConnectError('the domain is not verified by the organization, verify it or invite the person: permission denied', Code.PermissionDenied);
	expect(errorMessage(e)).toBe(m.auth_domain_not_verified());
});

test('one child organization over the plan says when the limit ends, also through refusal', () => {
	const refused = new ConnectError('plan limit reached: child_organizations: this limit ends after the first payment, which can take up to a day to arrive', Code.FailedPrecondition);
	expect(errorMessage(refused)).toBe(m.error_plan_limit_child_organizations());
	expect(errorMessage(refusal(refused))).toBe(m.error_plan_limit_child_organizations());
});

test('the refusals about an MSP and its child organizations have their own words', () => {
	const cases: [Code, string, string][] = [
		[Code.FailedPrecondition, 'organization has child organizations: failed precondition', m.error_org_has_children()],
		[Code.FailedPrecondition, 'organization already has members: failed precondition', m.error_org_has_members()],
		[Code.FailedPrecondition, 'child organization cannot have children: failed precondition', m.error_org_child_no_children()],
		[
			Code.FailedPrecondition,
			'with a second organization no instance admin could manage the installation: verify the email domain of your organization, or make somebody an instance admin who signs in with a password: failed precondition',
			m.error_org_second()
		],
		[Code.FailedPrecondition, 'requester is no longer an admin of the parent organization: failed precondition', m.error_support_requester_not_parent_admin()],
		[
			Code.FailedPrecondition,
			'this session is bound to the identity provider of your organization: have the organization verify the domain of your email and sign in again, or sign in with a password and a second factor if the organization allows it: failed precondition',
			m.error_msp_idp_bound()
		],
		[Code.InvalidArgument, 'limit not settable: own_storage: invalid argument', m.error_quota_not_settable({ limit: limitLabel('own_storage') })],
		[Code.PermissionDenied, 'owner or admin role in the parent organization required: permission denied', m.error_msp_role_required()],
		[Code.NotFound, 'quota not set: not found', m.error_quota_not_set()]
	];
	for (const [code, said, shown] of cases) expect(errorMessage(new ConnectError(said, code)), said).toBe(shown);
	// both windows that delete an organization toast refusal(e): the hint reaches them instead of the words of the server
	const parent = new ConnectError('organization has child organizations: failed precondition', Code.FailedPrecondition);
	expect(errorMessage(refusal(parent))).toBe(m.error_org_has_children());
});
