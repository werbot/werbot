import { render } from 'svelte/server';
import { expect, test, vi } from 'vitest';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import SsoTabs from './SsoTabs.svelte';

const page = vi.hoisted(() => ({
	url: new URL('http://localhost/settings/sso/saml'),
	data: { features: { features: [] as string[], planState: 'active', status: 'valid' }, session: { role: 0 } }
}));
vi.mock('$app/state', () => ({ page }));
vi.mock('#lib/ext/nav.js', () => ({
	navItems: [{ href: '/settings/sso/saml', label: () => 'SAML', feature: 'saml', tabOf: '/settings/sso' }]
}));

const body = (features: string[]) => {
	page.data.session.role = Role.OWNER;
	page.data.features.features = features;
	return render(SsoTabs).body;
};

test('OIDC alone makes no tab row', () => {
	expect(body([])).not.toContain('tablist');
});

test('the other kinds are tabs beside OIDC, the one of the address active', () => {
	const tabs = [...body(['saml']).matchAll(/<a\b[^>]*>/g)].map(([a]) => [a.match(/href="([^"]*)"/)?.[1], a.includes('aria-selected="true"')]);
	expect(tabs).toEqual([
		['/settings/sso', false],
		['/settings/sso/saml', true]
	]);
});
