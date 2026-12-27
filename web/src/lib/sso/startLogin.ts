import { Code, ConnectError } from '@connectrpc/connect';
import type { LoginMethod } from '#lib/gen/werbot/v1/auth_pb.js';
import { m } from '#lib/paraglide/messages.js';
import { ssoStartHref } from './login.js';

export type Method = Pick<LoginMethod, 'kind' | 'idpId' | 'name' | 'idpKind' | 'password'>;

/** The second login step, from the methods StartLogin offers for an email. */
export interface LoginChoice {
	/** redirect providers (OIDC, SAML): full page loads of their start routes */
	redirects: { name: string; href: string }[];
	/** form providers (LDAP): a login and password form for LoginExternal */
	forms: { id: string; name: string }[];
	/** the Werbot password is offered */
	password: boolean;
}

export function loginChoice(methods: Method[], next: string | null): LoginChoice {
	const choice: LoginChoice = { redirects: [], forms: [], password: false };
	for (const m of methods) {
		if (m.kind === 'password') choice.password = true;
		else if (m.password) choice.forms.push({ id: m.idpId, name: m.name });
		else choice.redirects.push({ name: m.name, href: ssoStartHref({ id: m.idpId, kind: m.idpKind }, next) });
	}
	return choice;
}

/**
 * With sso_enforced the answer has no password, yet a password still works for
 * an owner, who can turn the setting off when the identity provider is down, and
 * for whoever has another organization that allows it: only the server knows
 * them. The password link opens the field for everybody.
 */
export function passwordShown(choice: LoginChoice, passwordLink: boolean): boolean {
	return choice.password || passwordLink;
}

/**
 * What failToast says when the server refuses a password. Behind the password
 * link the provider may be the only way in; the server does not say so, and the
 * text is the same for an address without an account. Any other error passes.
 */
export function passwordRefusal(e: unknown, passwordLink: boolean): unknown {
	const refused = [Code.Unauthenticated, Code.InvalidArgument].includes(ConnectError.from(e).code);
	return passwordLink && refused ? m.auth_password_link_refused() : e;
}

/** A form provider a /login?idp=<id> link opens: its name and organization go on the form. */
export interface FormProvider {
	id: string;
	name: string;
	org: string;
}

type OrgMethods = { name: string; ssoMethods: Method[] };

/**
 * The form provider that id names among the organizations of the signed-in
 * user (ListMyOrganizations lists them where the user must sign in through
 * them: the switch to such an organization links here). Without a session, or
 * for any other id, null: the page shows the email step and says nothing, so
 * the link neither sends a password to an unnamed directory nor tells whether
 * the id exists.
 */
export async function linkedFormProvider(id: string | null, mine: () => Promise<{ organizations: OrgMethods[] }>): Promise<FormProvider | null> {
	if (!id) return null;
	let orgs: OrgMethods[];
	try {
		orgs = (await mine()).organizations;
	} catch {
		return null;
	}
	for (const o of orgs) {
		const p = o.ssoMethods.find((m) => m.password && m.idpId === id);
		if (p) return { id, name: p.name, org: o.name };
	}
	return null;
}
