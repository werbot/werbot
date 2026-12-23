import { m } from '#lib/paraglide/messages.js';

type Provider = { id: string; enabled: boolean } | null | undefined;

// p is enabled and others has nobody else
const alone = (p: Provider, others: { id: string }[]) => !!p?.enabled && others.every((x) => x.id === p.id);

const warning = (first: string, ssoRequired?: boolean) =>
	[first, m.sso_lockout(), ssoRequired === false ? '' : m.sso_lockout_required(), m.sso_lockout_check()].filter(Boolean).join(' ');

/**
 * The warning of a dialog that switches off or deletes provider p: empty unless p is enabled and no other provider
 * can sign in. providers is what AuthService.ListIdentityProviders answers: the enabled ones of every kind.
 * ssoRequired is absent where the page does not know it.
 */
export const lastProviderWarning = (p: Provider, providers: { id: string }[], ssoRequired?: boolean): string =>
	alone(p, providers) ? warning(m.sso_last_provider(), ssoRequired) : '';

/**
 * The same for a leftover of a function the plan lacks: it signs nobody in, so it warns only when no other provider is
 * switched on. providers are the sign-in list and the stored enabled ones.
 */
export const leftoverProviderWarning = (p: Provider, providers: { id: string }[]): string =>
	alone(p, providers) ? warning(m.sso_no_other_provider()) : '';
