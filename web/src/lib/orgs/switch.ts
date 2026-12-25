import { Code, ConnectError } from '@connectrpc/connect';
import { page } from '$app/state';
import { auth } from '#lib/api.js';
import { failToast } from '#lib/errors.js';
import type { LoginMethod, MyOrganization } from '#lib/gen/werbot/v1/auth_pb.js';
import { safeNext } from '#lib/next.js';
import { ssoStartHref } from '#lib/sso/login.js';
import { requestStepUp } from '#lib/stepup.svelte.js';
import { m } from '#lib/paraglide/messages.js';

export type Org = Pick<MyOrganization, 'id' | 'name'> & { ssoMethods: Pick<LoginMethod, 'idpId' | 'idpKind' | 'password'>[] };

/** What a switch needs from the browser; tests pass fakes. */
export interface SwitchDeps {
	switchOrg: (orgId: string) => Promise<unknown>;
	/** the step-up dialog; true once a factor was confirmed */
	stepUp: () => Promise<boolean>;
	/** a full page load */
	go: (href: string) => void;
	fail: (e: unknown) => void;
	/** tells the other tabs of this browser */
	announce: () => void;
	/** reloads the layout's session, so the shell shows the organization opened in place */
	refresh: () => Promise<void>;
}

// The switch replaces the session cookie, which every tab of the browser
// shares: the other tabs reload, so none shows one organization while acting
// in another. One channel object posts and listens, and a channel never gets
// its own messages, so the tab that switched does not reload itself.
let channel: BroadcastChannel | undefined;
const tabs = () => (channel ??= new BroadcastChannel('werbot-org'));

/** Calls reload when another tab switched the organization; returns the unsubscribe. */
export function onOrgSwitched(reload: () => void): () => void {
	const listener = () => reload();
	tabs().addEventListener('message', listener);
	return () => tabs().removeEventListener('message', listener);
}

const browser: SwitchDeps = {
	switchOrg: (orgId) => auth.switchOrganization({ orgId }),
	stepUp: requestStepUp,
	go: (href) => location.assign(href),
	fail: failToast,
	announce: () => tabs().postMessage('switched'),
	refresh: () => import('$app/navigation').then((n) => n.invalidateAll())
};

// SwitchOrganization's FailedPrecondition texts (internal/identity)
const refusal = (e: unknown, text: string) => {
	const err = ConnectError.from(e);
	return err.code === Code.FailedPrecondition && err.rawMessage.startsWith(text);
};

async function attempt(orgId: string, deps: SwitchDeps): Promise<unknown> {
	try {
		await deps.switchOrg(orgId);
		return null;
	} catch (e) {
		return e;
	}
}

/**
 * Where an identity provider of the organization signs the user in, coming back
 * to next. A form provider's link opens its form only for a signed-in user
 * whose organizations list it, as here (linkedFormProvider in #lib/sso/startLogin).
 */
function ssoHref(sso: Org['ssoMethods'][number], next: string): string {
	if (!sso.password) return ssoStartHref({ id: sso.idpId, kind: sso.idpKind }, next);
	return `/login?idp=${encodeURIComponent(sso.idpId)}&next=${encodeURIComponent(safeNext(next))}`;
}

/**
 * Opens org in this browser: true once the session acts there. "mfa required"
 * opens the step-up dialog (the interceptor leaves AuthService alone) and
 * retries once; "organization requires sso" sends the browser to the first
 * identity provider of org, which returns to next. Never switches back.
 */
export async function switchOrganization(org: Org, next: string, deps: SwitchDeps = browser): Promise<boolean> {
	let err = await attempt(org.id, deps);
	if (err && refusal(err, 'mfa required')) {
		if (!(await deps.stepUp())) return false;
		err = await attempt(org.id, deps);
	}
	if (!err) {
		deps.announce();
		return true;
	}
	const sso = org.ssoMethods[0];
	if (refusal(err, 'organization requires sso') && sso) deps.go(ssoHref(sso, next));
	else if (refusal(err, 'organization requires sso')) deps.fail(m.org_requires_sso());
	else if (refusal(err, 'sign in again to open another organization')) deps.fail(page.data.support ? m.org_switch_support() : m.org_switch_restricted());
	else deps.fail(err);
	return false;
}

/** The switcher's switch: the new organization opens on the dashboard. */
export async function openOrganization(org: Org, deps: SwitchDeps = browser): Promise<void> {
	if (await switchOrganization(org, '/', deps)) deps.go('/');
}

const UUID = '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}';
// the spellings Go's uuid.Parse takes
const ID_HINT = new RegExp(`^(?:(?:urn:uuid:)?${UUID}|\\{${UUID}\\}|[0-9a-f]{32})$`, 'i');
const hex = (s: string) => s.toLowerCase().replace(/^urn:uuid:/, '').replace(/[^0-9a-f]/g, '');

/** The server's rule (oauth matchOrgHint): an id hint matches only the id, any other hint the name in any case. */
function matches(hint: string, org: Pick<Org, 'id' | 'name'>): boolean {
	if (ID_HINT.test(hint)) return hex(hint) === hex(org.id);
	return hint.toLowerCase() === org.name.toLowerCase();
}

/** The one organization of orgs that hint names; two by the same name are none. */
export function matchOrganization(hint: string, orgs: Org[]): Org | undefined {
	const found = hint ? orgs.filter((o) => matches(hint, o)) : [];
	return found.length === 1 ? found[0] : undefined;
}

/** An organization's name inside a sentence: first strong isolate … pop, so a right-to-left name keeps the sentence in order. */
export const isolate = (name: string): string => `\u2068${name}\u2069`;

export type ConsentTarget = { kind: 'here' } | { kind: 'switch'; org: Org } | { kind: 'missing' } | { kind: 'restricted' };

/**
 * Where a CLI sign-in that names hint is approved: here (no hint, or the
 * session's organization), after a switch to org, or nowhere — the user is no
 * member (missing), or the session opens no other organization (restricted).
 */
export function consentTarget(hint: string, mine: { organizations: Org[]; restricted: boolean }, current: Pick<Org, 'id' | 'name'>): ConsentTarget {
	if (!hint || matches(hint, current)) return { kind: 'here' };
	if (mine.restricted) return { kind: 'restricted' };
	const org = matchOrganization(hint, mine.organizations);
	return org ? { kind: 'switch', org } : { kind: 'missing' };
}

/**
 * The step before a consent's approval: opens the organization the sign-in
 * names, then reads the request again there (a URL client describes its agent
 * only in the organization it asked for). The switch comes first, as an
 * approved code ends with the session that approved it and a switch replaces
 * the session; nothing switches back. approve: go on now; false when the
 * browser left for an identity provider, the step-up was cancelled, or the
 * request read again names an agent the user must see first. request: that
 * request, set once the browser acts in the organization. A failed read throws.
 */
export async function enterConsent<T extends object>(
	target: ConsentTarget,
	next: string,
	reread: () => Promise<T>,
	deps: SwitchDeps = browser
): Promise<{ approve: boolean; request?: T }> {
	if (target.kind !== 'switch') return { approve: target.kind === 'here' };
	if (!(await switchOrganization(target.org, next, deps))) return { approve: false };
	const request = await reread();
	await deps.refresh();
	return { approve: !('agentName' in request && request.agentName), request };
}

/** consentTarget with the caller's organizations, read only when there is a hint. */
export async function loadConsentTarget(hint: string, current: Pick<Org, 'id' | 'name'> | undefined): Promise<ConsentTarget> {
	if (!hint) return { kind: 'here' };
	return consentTarget(hint, await auth.listMyOrganizations({}), current ?? { id: '', name: '' });
}
