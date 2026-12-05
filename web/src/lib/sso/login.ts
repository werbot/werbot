import type { IdentityProviderRef } from '#lib/gen/werbot/v1/auth_pb.js';
import { safeNext } from '#lib/next.js';

/**
 * Start route of a redirect identity provider: OIDC has its own namespace,
 * module connectors (SAML) start under /api/sso/<kind>/. A server route, so
 * the caller opens it with a full page load.
 */
export function ssoStartHref(p: Pick<IdentityProviderRef, 'id' | 'kind'>, next: string | null): string {
	const base = p.kind === 'oidc' ? `/api/oidc/${encodeURIComponent(p.id)}` : `/api/sso/${encodeURIComponent(p.kind)}/${encodeURIComponent(p.id)}`;
	return `${base}/start?next=${encodeURIComponent(safeNext(next))}`;
}

/** The `?error=` values a failed identity provider callback redirects to /login with. */
export function isSSOError(param: string | null): boolean {
	return param === 'oidc' || param === 'sso';
}
