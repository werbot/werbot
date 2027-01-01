import { expect, test } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { ssoErrorText, ssoStartHref } from './login.js';

test('ssoStartHref picks start route by kind', () => {
	expect(ssoStartHref({ id: 'a1', kind: 'oidc' }, '/resources/hosts?tab=1')).toBe('/api/oidc/a1/start?next=%2Fresources%2Fhosts%3Ftab%3D1');
	expect(ssoStartHref({ id: 'b2', kind: 'saml' }, '/resources/hosts')).toBe('/api/sso/saml/b2/start?next=%2Fresources%2Fhosts');
	expect(ssoStartHref({ id: 'b2', kind: 'saml' }, null)).toBe('/api/sso/saml/b2/start?next=%2F');
	// a next outside this origin falls back to the root
	expect(ssoStartHref({ id: 'a1', kind: 'oidc' }, '//elsewhere.example')).toBe('/api/oidc/a1/start?next=%2F');
});

test('ssoErrorText', () => {
	expect(ssoErrorText('sso')).toBe(m.auth_oidc_failed());
	expect(ssoErrorText('oidc')).toBe(m.auth_oidc_failed());
	expect(ssoErrorText('busy')).toBe(m.error_busy());
	expect(ssoErrorText('domain')).toBe(m.auth_domain_not_verified());
	expect(ssoErrorText('other')).toBe('');
	expect(ssoErrorText('')).toBe('');
	expect(ssoErrorText(null)).toBe('');
});
