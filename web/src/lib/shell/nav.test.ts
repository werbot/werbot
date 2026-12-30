import { expect, test, vi } from 'vitest';
import { blockedRedirect, blockedSections, groupHeading, itemFor, navSections as sections, pageSection, sectionFor, type NavSection, type SectionId } from './nav';

// stand-ins for the EE overlay: every item needs a feature, so the core tests below see none of them
vi.mock('#lib/ext/nav.js', () => ({
	navItems: [
		{ href: '/ee/reviews', label: () => 'Reviews', icon: 'filter_check', feature: 'access_reviews', section: 'organization' },
		{ href: '/ee/oncall', label: () => 'On-call', icon: 'people', feature: 'oncall' },
		{ href: '/ee/moderation', label: () => 'Moderation', icon: 'eye', feature: 'moderation', group: () => 'Activity' },
		{ href: '/ee/instance', label: () => 'Instance item', icon: 'award', feature: 'saml', section: 'instance' }
	]
}));
vi.mock('#lib/ext/settings.js', () => ({
	settingsSections: [{ href: '/settings/license', label: () => 'License', icon: 'key', feature: 'saml', roles: ['owner'] }]
}));

const NONE = { features: [] };
const navSections = (manager: boolean, instanceAdmin = false) => sections(manager, NONE, manager ? 'owner' : 'member', instanceAdmin);
const hrefs = (s: { items: { href: string }[] }) => s.items.map((i) => i.href);
const byId = (manager: boolean, id: string) => navSections(manager).find((s) => s.id === id)!;

test('member sections', () => {
	const s = navSections(false);
	expect(s.map((x) => x.id)).toEqual(['dashboard', 'access', 'profile']);
	expect(hrefs(s[1])).toEqual(['/sessions', '/requests', '/agents']);
	expect(s.flatMap(hrefs)).not.toContain('/settings');
	expect(hrefs(s[2])).toEqual(['/profile', '/profile/keys', '/profile/mfa', '/profile/cli-sessions']);
});

test('manager sections', () => {
	expect(hrefs(byId(true, 'access'))).toEqual(['/resources', '/resources/presets', '/gateways', '/hosts', '/sessions', '/requests', '/agents', '/locks', '/policies/approvals', '/policies/commands', '/policies/paths', '/policies/terminal', '/policies/mfa', '/policies/custom']);
	expect(hrefs(byId(true, 'organization'))).toEqual(['/members', '/teams', '/settings/sso', '/settings/domains', '/settings/support-access', '/settings/ca', '/settings/audit-export', '/settings/secret-stores', '/audit', '/settings/organization', '/settings/usage', '/settings']);
	expect(hrefs(byId(true, 'profile'))).toEqual(['/profile', '/profile/keys', '/profile/mfa', '/profile/cli-sessions']);
});

test('group headings', () => {
	const headings = (items: Parameters<typeof groupHeading>[0]) => items.map((_, i) => groupHeading(items, i)).filter(Boolean);
	expect(headings(byId(true, 'access').items)).toEqual(['Infrastructure', 'Activity', 'Policies']);
	expect(headings(byId(true, 'organization').items)).toEqual(['People', 'Security', 'General']);
	// one group alone gets no heading
	expect(headings(byId(false, 'access').items)).toEqual([]);
	expect(headings(byId(true, 'profile').items)).toEqual([]);
});

test('the instance section is shown to instance admins only, whatever the role', () => {
	const instance = ['/instance/organizations', '/instance/settings', '/instance/audit', '/instance/users', '/instance/support-access'];
	expect(navSections(false, true).map((x) => x.id)).toEqual(['dashboard', 'access', 'instance', 'profile']);
	expect(hrefs(navSections(false, true).find((s) => s.id === 'instance')!)).toEqual(instance);
	expect(navSections(true, true).map((x) => x.id)).toEqual(['dashboard', 'access', 'organization', 'instance', 'profile']);
	expect(navSections(true).map((x) => x.id)).not.toContain('instance');
	expect(navSections(true).flatMap(hrefs).filter((h) => h.startsWith('/instance'))).toEqual([]);
	// an extension item of the section joins it when licensed
	const ext = sections(false, { features: ['saml'] }, 'member', true).find((s) => s.id === 'instance')!;
	expect(hrefs(ext)).toEqual([...instance, '/ee/instance']);
	expect(sections(true, { features: ['saml'] }, 'owner', false).flatMap(hrefs)).not.toContain('/ee/instance');
	expect(sectionFor(navSections(false, true), '/instance/audit').id).toBe('instance');
});

test('a blocked organization opens the reason, the own account and the installation', () => {
	for (const open of ['/blocked', '/profile', '/profile/mfa', '/profile/delete/token', '/instance/organizations', '/ee/instance']) expect(blockedRedirect(open), open).toBe('');
	for (const closed of ['/', '/resources', '/profile/keys', '/profile/cli-sessions', '/settings/organization', '/requests', '/instances', '/ee/oncall']) {
		expect(blockedRedirect(closed), closed).toBe('/blocked');
	}
	expect(blockedSections(navSections(true)).map((s) => [s.id, s.href, hrefs(s)])).toEqual([
		['dashboard', '/', []],
		['profile', '/profile', ['/profile', '/profile/mfa']]
	]);
	expect(blockedSections(navSections(false, true)).map((s) => s.id)).toEqual(['dashboard', 'instance', 'profile']);
	expect(sectionFor(blockedSections(navSections(true)), '/blocked').id).toBe('dashboard');
});

test('dashboard has no column', () => {
	const d = sectionFor(navSections(true), '/');
	expect(d.id).toBe('dashboard');
	expect(d.items.length).toBe(0);
});

test('nested paths', () => {
	const s = navSections(true);
	expect(sectionFor(s, '/resources/7f0c-1').id).toBe('access');
	expect(sectionFor(s, '/profile/delete/tok').id).toBe('profile');
	const profile = byId(true, 'profile');
	expect(itemFor(profile, '/profile/keys')?.href).toBe('/profile/keys');
	expect(itemFor(profile, '/profile/mfa')?.href).toBe('/profile/mfa');
	expect(itemFor(byId(true, 'access'), '/resources/presets')?.href).toBe('/resources/presets');
	expect(itemFor(byId(true, 'access'), '/resources/7f0c-1')?.href).toBe('/resources');
	expect(itemFor(byId(true, 'organization'), '/settings/sso')?.href).toBe('/settings/sso');
	expect(itemFor(byId(true, 'organization'), '/settings/ca')?.href).toBe('/settings/ca');
	expect(itemFor(byId(true, 'organization'), '/settings/audit-export')?.href).toBe('/settings/audit-export');
	expect(itemFor(byId(true, 'organization'), '/settings/secret-stores')?.href).toBe('/settings/secret-stores');
	expect(itemFor(byId(true, 'organization'), '/settings/usage')?.href).toBe('/settings/usage');
	expect(itemFor(byId(true, 'access'), '/hosts/tokens')?.href).toBe('/hosts');
	expect(itemFor(profile, '/profile/delete/tok')?.href).toBe('/profile');
});

test('unknown path', () => {
	expect(sectionFor(navSections(true), '/nope').id).toBe('dashboard');
});

// an extension page may sit under the prefix of another section's item (EE /settings/license): the longest match wins
test('the longest matching item picks the section', () => {
	const s = (id: SectionId, href: string): NavSection => ({ id, label: () => id, icon: 'person', href, items: [{ href, label: () => id, icon: 'person' }] });
	const both = [s('organization', '/settings'), s('instance', '/settings/license')];
	expect(sectionFor(both, '/settings/license').id).toBe('instance');
	expect(sectionFor(both, '/settings/sso').id).toBe('organization');
});

test('extension items join their section when licensed', () => {
	const f = { features: ['access_reviews', 'oncall', 'saml'] };
	const ids = (role: string, manager = true) => sections(manager, f, role);
	const org = ids('owner').find((s) => s.id === 'organization')!;
	expect(hrefs(org)).toEqual(['/members', '/teams', '/settings/sso', '/settings/domains', '/settings/support-access', '/settings/ca', '/settings/audit-export', '/settings/secret-stores', '/audit', '/settings/license', '/settings/organization', '/settings/usage', '/settings', '/ee/reviews']);
	// a settings section sits in the Security group; it adds no second heading
	expect(org.items.find((i) => i.href === '/settings/license')?.group?.()).toBe('Security');
	expect(org.items.map((_, i) => groupHeading(org.items, i)).filter(Boolean)).toEqual(['People', 'Security', 'General']);
	// no section given: Access
	expect(hrefs(ids('member', false).find((s) => s.id === 'access')!)).toContain('/ee/oncall');
	// roles: the owner-only section is hidden from an admin
	expect(hrefs(ids('admin').find((s) => s.id === 'organization')!)).not.toContain('/settings/license');
	// unlicensed: hidden
	expect(sections(true, { features: ['saml'] }, 'owner').flatMap(hrefs)).not.toContain('/ee/reviews');
});

test('an item of a lacking function stays while something is left of its page', () => {
	const has = (left: string[], role = 'owner') => sections(true, { features: [], left }, role).flatMap(hrefs).includes('/ee/oncall');
	expect(has(['/ee/oncall'])).toBe(true);
	expect(has([])).toBe(false);
});

// no column comes or goes with the answer or with the last removal: the section is that of the page the menu could show
test('a page that may have something left keeps its section without its entry', () => {
	const none = sections(true, { features: [] }, 'owner');
	const may = sections(true, { features: [], left: ['/ee/oncall'] }, 'owner');
	expect(sectionFor(none, '/ee/oncall').id).toBe('dashboard');
	const s = pageSection(none, may, '/ee/oncall');
	expect(s.id).toBe('access');
	expect(s).toBe(none.find((x) => x.id === 'access'));
	expect(hrefs(s)).not.toContain('/ee/oncall');
	expect(pageSection(may, may, '/ee/oncall').id).toBe('access');
	expect(pageSection(none, may, '/').id).toBe('dashboard');
});

test('an extension item of a core group joins that group', () => {
	const access = sections(true, { features: ['moderation'] }, 'owner').find((s) => s.id === 'access')!;
	expect(hrefs(access)).toEqual(['/resources', '/resources/presets', '/gateways', '/hosts', '/sessions', '/requests', '/agents', '/locks', '/ee/moderation', '/policies/approvals', '/policies/commands', '/policies/paths', '/policies/terminal', '/policies/mfa', '/policies/custom']);
	expect(access.items.map((_, i) => groupHeading(access.items, i)).filter(Boolean)).toEqual(['Infrastructure', 'Activity', 'Policies']);
});

test('every menu item has its own icon across all sections', () => {
	const items = navSections(true, true).flatMap((s) => s.items);
	const repeats = items.filter((it, i) => items.findIndex((x) => x.icon === it.icon) !== i).map((it) => `${it.icon} ${it.href}`);
	expect(items.length).toBeGreaterThan(20);
	expect(repeats).toEqual([]);
});

// menu pages that have no empty state; any other menu page must have one
const withoutEmptyState = ['/settings/ca', '/settings', '/settings/organization', '/profile', '/instance/settings', '/instance/users'];
const pages = import.meta.glob('/src/routes/**/+page.svelte', { query: '?raw', import: 'default', eager: true }) as Record<string, string>;

test('every empty state of a menu page shows its menu icon', () => {
	const items = navSections(true, true).flatMap((s) => s.items);
	const wrong: string[] = [];
	for (const { href, icon } of items) {
		const src = pages[`/src/routes/(app)${href}/+page.svelte`];
		const icons = [...(src ?? '').matchAll(/<EmptyState\b[^>]*?\bicon="([^"]+)"/g)].map((x) => x[1]);
		const empties = (src ?? '').split('<EmptyState').length - 1;
		if (src === undefined) wrong.push(`${href}: no page`);
		else if (withoutEmptyState.includes(href)) {
			if (empties > 0) wrong.push(`${href}: has an empty state, drop it from withoutEmptyState`);
		} else if (empties === 0) wrong.push(`${href}: no empty state`);
		else if (icons.length !== empties || icons.some((i) => i !== icon)) wrong.push(`${href}: ${icons.join(',') || 'no icon'} instead of ${icon}`);
	}
	expect(items.length).toBeGreaterThan(20);
	expect(wrong).toEqual([]);
});
