import type { IdentityProviderRef } from '#lib/gen/werbot/v1/auth_pb.js';
import { safeNext } from '#lib/next.js';
import { m } from '#lib/paraglide/messages.js';

/**
 * Start route of a redirect identity provider: OIDC has its own namespace,
 * module connectors (SAML) start under /api/sso/<kind>/. A server route, so
 * the caller opens it with a full page load.
 */
export function ssoStartHref(p: Pick<IdentityProviderRef, 'id' | 'kind'>, next: string | null): string {
	const base = p.kind === 'oidc' ? `/api/oidc/${encodeURIComponent(p.id)}` : `/api/sso/${encodeURIComponent(p.kind)}/${encodeURIComponent(p.id)}`;
	return `${base}/start?next=${encodeURIComponent(safeNext(next))}`;
}

/** What to say about the `?error=` that a failed identity provider callback redirects to /login with; '' for any other value. */
export function ssoErrorText(param: string | null): string {
	if (param === 'busy') return m.error_busy();
	if (param === 'domain') return m.auth_domain_not_verified();
	return param === 'oidc' || param === 'sso' ? m.auth_oidc_failed() : '';
}
