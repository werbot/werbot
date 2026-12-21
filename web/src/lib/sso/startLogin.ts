import type { LoginMethod } from '#lib/gen/werbot/v1/auth_pb.js';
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
 * With sso_enforced the answer has no password, yet an owner's password still
 * works: the owner link opens the field, so an owner can turn the setting off
 * when the identity provider is down.
 */
export function passwordShown(choice: LoginChoice, ownerLink: boolean): boolean {
	return choice.password || ownerLink;
}
