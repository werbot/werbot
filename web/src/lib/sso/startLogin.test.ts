import { Code, ConnectError } from '@connectrpc/connect';
import { expect, test } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { linkedFormProvider, loginChoice, passwordRefusal, passwordShown, type Method } from './startLogin.js';

const password: Method = { kind: 'password', idpId: '', name: '', idpKind: '', password: false };
const oidc: Method = { kind: 'sso', idpId: 'a1', name: 'Okta', idpKind: 'oidc', password: false };
const saml: Method = { kind: 'sso', idpId: 'b2', name: 'ADFS', idpKind: 'saml', password: false };
const ldap: Method = { kind: 'sso', idpId: 'c3', name: 'Directory', idpKind: 'ldap', password: true };

test('password only', () => {
	const c = loginChoice([password], '/resources/hosts');
	expect(c).toEqual({ redirects: [], forms: [], password: true });
	expect(passwordShown(c, false)).toBe(true);
});

test('sso methods link to start routes with next', () => {
	const c = loginChoice([oidc, saml, password], '/resources/hosts?tab=1');
	expect(c.redirects).toEqual([
		{ name: 'Okta', href: '/api/oidc/a1/start?next=%2Fresources%2Fhosts%3Ftab%3D1' },
		{ name: 'ADFS', href: '/api/sso/saml/b2/start?next=%2Fresources%2Fhosts%3Ftab%3D1' }
	]);
	expect(c.forms).toEqual([]);
	expect(c.password).toBe(true);
	// a next outside this origin falls back to the root
	expect(loginChoice([oidc], '//elsewhere.example').redirects[0].href).toBe('/api/oidc/a1/start?next=%2F');
});

test('ldap opens the form', () => {
	const c = loginChoice([ldap, oidc, password], '/');
	// a form provider has no start route: the page opens its login and password form
	expect(c.forms).toEqual([{ id: 'c3', name: 'Directory' }]);
	expect(c.redirects.map((r) => r.name)).toEqual(['Okta']);
});

test('sso enforced hides password until the password link', () => {
	// with sso_enforced the answer has no password method
	const c = loginChoice([oidc, ldap], '/');
	expect(c.password).toBe(false);
	expect(passwordShown(c, false)).toBe(false);
	// the link opens the password field
	expect(passwordShown(c, true)).toBe(true);
});

test('a password refused behind the link names the provider; every other error keeps its text', () => {
	const refused = [new ConnectError('invalid credentials: unauthenticated', Code.Unauthenticated), new ConnectError('password: too long', Code.InvalidArgument)];
	const others = [
		new ConnectError('too many requests', Code.ResourceExhausted),
		new ConnectError('membership disabled: permission denied', Code.PermissionDenied),
		new ConnectError('busy, try again later: unavailable', Code.Unavailable),
		new ConnectError('internal', Code.Internal),
		new TypeError('Failed to fetch')
	];
	for (const e of refused) {
		expect(passwordRefusal(e, true)).toBe(m.auth_password_link_refused());
		expect(passwordRefusal(e, false)).toBe(e);
	}
	for (const e of others) expect(passwordRefusal(e, true)).toBe(e);
});

test('form provider link opens only a provider of the user\'s organizations', async () => {
	const mine = async () => ({
		organizations: [
			{ name: 'Acme', ssoMethods: [] },
			{ name: 'Beta', ssoMethods: [oidc, ldap] }
		]
	});
	// a form provider of one of the user's organizations: named, with its organization
	await expect(linkedFormProvider('c3', mine)).resolves.toEqual({ id: 'c3', name: 'Directory', org: 'Beta' });
	// an id outside the user's organizations, or of a redirect provider, opens no form
	await expect(linkedFormProvider('elsewhere', mine)).resolves.toBeNull();
	await expect(linkedFormProvider('a1', mine)).resolves.toBeNull();
	// no link, no lookup
	let asked = false;
	await expect(linkedFormProvider(null, async () => ((asked = true), mine()))).resolves.toBeNull();
	expect(asked).toBe(false);
	// without a session the list fails: the email step, as for an unknown id
	await expect(linkedFormProvider('c3', () => Promise.reject(new Error('unauthenticated')))).resolves.toBeNull();
});
