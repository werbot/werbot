import { expect, test, vi } from 'vitest';
import { blockedRedirect, blockedSections, groupHeading, itemFor, navSections as sections, pageSection, sectionFor, tabsOf, type NavSection, type SectionId } from './nav';

// stand-ins for the EE overlay: every item needs a feature, so the core tests below see none of them
vi.mock('#lib/ext/nav.js', () => ({
	navItems: [
		{ href: '/ee/reviews', label: () => 'Reviews', icon: 'filter_check', feature: 'access_reviews', section: 'activity', group: () => 'Control' },
		{ href: '/ee/oncall', label: () => 'On-call', icon: 'people', feature: 'oncall', section: 'settings', group: () => 'Integrations' },
		{ href: '/ee/moderation', label: () => 'Moderation', icon: 'eye', feature: 'moderation', section: 'activity', group: () => 'Work' },
		{ href: '/ee/instance', label: () => 'Instance item', icon: 'award', feature: 'saml', section: 'instance' },
		{ href: '/settings/license', label: () => 'License', icon: 'key', feature: 'saml', roles: ['owner'], section: 'instance' },
		{ href: '/ee/odd', label: () => 'Odd item', icon: 'award', feature: 'odd', section: 'people', group: () => 'Odd' },
		{ href: '/settings/sso/saml', label: () => 'SAML', icon: 'enter', feature: 'saml', roles: ['owner', 'admin'], section: 'people', tabOf: '/settings/sso' }
	]
}));

const NONE = { features: [] };
const navSections = (manager: boolean, instanceAdmin = false) => sections(manager, NONE, manager ? 'owner' : 'member', instanceAdmin);
const hrefs = (s: { items: { href: string }[] }) => s.items.map((i) => i.href);
const byId = (manager: boolean, id: string) => navSections(manager).find((s) => s.id === id)!;

const shape = (s: NavSection) => s.items.map((i) => `${i.group?.() ?? ''} ${i.href}`.trim());

test('sections and items of an owner', () => {
	expect(Object.fromEntries(navSections(true).map((s) => [s.id, shape(s)]))).toEqual({
		dashboard: [],
		activity: ['Work /sessions', 'Work /requests', 'Work /agents', 'Control /locks', 'Control /audit'],
		resources: ['Infrastructure /resources', 'Infrastructure /resources/presets', 'Infrastructure /gateways', 'Infrastructure /hosts', 'Credentials /settings/secret-stores', 'Credentials /settings/ca'],
		policies: ['Getting access /policies/approvals', 'Getting access /policies/mfa', 'In session /policies/commands', 'In session /policies/paths', 'In session /policies/terminal', 'Advanced /policies/custom'],
		people: ['People /members', 'People /teams', 'Sign-in /settings/sso', 'Sign-in /settings/domains'],
		settings: ['General /settings', 'General /settings/usage', 'General /settings/support-access', 'Data /settings/audit-export', 'Data /settings/organization'],
		profile: ['/profile', '/profile/keys', '/profile/mfa', '/profile/cli-sessions']
	});
	expect(navSections(true).map((s) => s.id)).toEqual(['dashboard', 'activity', 'resources', 'policies', 'people', 'settings', 'profile']);
});

test('an admin has the menu of an owner', () => {
	const menu = (role: string) => sections(true, NONE, role).map((s) => [s.id, shape(s)]);
	expect(menu('admin')).toEqual(menu('owner'));
});

test('a member has the dashboard, activity and the profile', () => {
	expect(navSections(false).map((s) => s.id)).toEqual(['dashboard', 'activity', 'profile']);
	expect(shape(byId(false, 'activity'))).toEqual(['Work /sessions', 'Work /requests', 'Work /agents']);
});

test('group headings', () => {
	const headings = (id: string, manager = true) => {
		const { items } = byId(manager, id);
		return items.map((_, i) => groupHeading(items, i)).filter(Boolean);
	};
	expect(headings('activity')).toEqual(['Work', 'Control']);
	expect(headings('resources')).toEqual(['Infrastructure', 'Credentials']);
	expect(headings('policies')).toEqual(['Getting access', 'In session', 'Advanced']);
	expect(headings('people')).toEqual(['People', 'Sign-in']);
	expect(headings('settings')).toEqual(['General', 'Data']);
	// one group alone gets no heading
	expect(headings('activity', false)).toEqual([]);
	expect(headings('profile')).toEqual([]);
});

test('a group of extension items alone keeps its declared place', () => {
	const s = sections(true, { features: ['oncall'] }, 'owner').find((x) => x.id === 'settings')!;
	expect(s.items.map((_, i) => groupHeading(s.items, i)).filter(Boolean)).toEqual(['General', 'Integrations', 'Data']);
});

test('an item of an undeclared group ends its section', () => {
	const s = sections(true, { features: ['odd'] }, 'owner').find((x) => x.id === 'people')!;
	expect(hrefs(s).at(-1)).toBe('/ee/odd');
});

test('the section follows the longest matching address', () => {
	const at = (path: string) => sectionFor(navSections(true, true), path).id;
	expect(['/settings', '/settings/sso', '/settings/sso/saml', '/settings/secret-stores', '/settings/ca', '/audit', '/hosts/tokens'].map(at))
		.toEqual(['settings', 'people', 'people', 'resources', 'resources', 'activity', 'resources']);
});

test('the instance section is shown to instance admins only, whatever the role', () => {
	const instance = ['/instance/organizations', '/instance/settings', '/instance/audit', '/instance/users', '/instance/support-access'];
	expect(navSections(false, true).map((x) => x.id)).toEqual(['dashboard', 'activity', 'instance', 'profile']);
	expect(hrefs(navSections(false, true).find((s) => s.id === 'instance')!)).toEqual(instance);
	expect(navSections(true, true).map((x) => x.id)).toEqual(['dashboard', 'activity', 'resources', 'policies', 'people', 'settings', 'instance', 'profile']);
	expect(navSections(true).map((x) => x.id)).not.toContain('instance');
	expect(navSections(true).flatMap(hrefs).filter((h) => h.startsWith('/instance'))).toEqual([]);
	// an extension item of the section joins it when licensed
	const ext = sections(false, { features: ['saml'] }, 'member', true).find((s) => s.id === 'instance')!;
	expect(hrefs(ext)).toEqual([...instance, '/ee/instance']);
	expect(sections(true, { features: ['saml'] }, 'owner', false).flatMap(hrefs)).not.toContain('/ee/instance');
	expect(sectionFor(navSections(false, true), '/instance/audit').id).toBe('instance');
	expect(sectionFor(sections(true, { features: ['saml'] }, 'owner', true), '/settings/license').id).toBe('instance');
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
	expect(sectionFor(s, '/resources/7f0c-1').id).toBe('resources');
	expect(sectionFor(s, '/profile/delete/tok').id).toBe('profile');
	const profile = byId(true, 'profile');
	expect(itemFor(profile, '/profile/keys')?.href).toBe('/profile/keys');
	expect(itemFor(profile, '/profile/mfa')?.href).toBe('/profile/mfa');
	expect(itemFor(byId(true, 'resources'), '/resources/presets')?.href).toBe('/resources/presets');
	expect(itemFor(byId(true, 'resources'), '/resources/7f0c-1')?.href).toBe('/resources');
	expect(itemFor(byId(true, 'people'), '/settings/sso')?.href).toBe('/settings/sso');
	expect(itemFor(byId(true, 'resources'), '/settings/ca')?.href).toBe('/settings/ca');
	expect(itemFor(byId(true, 'settings'), '/settings/audit-export')?.href).toBe('/settings/audit-export');
	expect(itemFor(byId(true, 'resources'), '/settings/secret-stores')?.href).toBe('/settings/secret-stores');
	expect(itemFor(byId(true, 'settings'), '/settings/usage')?.href).toBe('/settings/usage');
	expect(itemFor(byId(true, 'resources'), '/hosts/tokens')?.href).toBe('/hosts');
	expect(itemFor(profile, '/profile/delete/tok')?.href).toBe('/profile');
});

test('unknown path', () => {
	expect(sectionFor(navSections(true), '/nope').id).toBe('dashboard');
});

// an extension page may sit under the prefix of another section's item (EE /settings/license): the longest match wins
test('the longest matching item picks the section', () => {
	const s = (id: SectionId, href: string): NavSection => ({ id, label: () => id, icon: 'person', href, items: [{ href, label: () => id, icon: 'person' }] });
	const both = [s('settings', '/settings'), s('instance', '/settings/license')];
	expect(sectionFor(both, '/settings/license').id).toBe('instance');
	expect(sectionFor(both, '/settings/sso').id).toBe('settings');
});

test('extension items join their section when licensed', () => {
	const f = { features: ['access_reviews', 'oncall', 'saml'] };
	const ids = (role: string, manager = true, admin = false) => sections(manager, f, role, admin);
	const of = (id: SectionId, role = 'owner', manager = true) => hrefs(ids(role, manager).find((s) => s.id === id)!);
	// an item ends its group
	expect(of('activity')).toEqual(['/sessions', '/requests', '/agents', '/locks', '/audit', '/ee/reviews']);
	expect(of('settings')).toEqual(['/settings', '/settings/usage', '/settings/support-access', '/ee/oncall', '/settings/audit-export', '/settings/organization']);
	// a member gets those of the sections they have
	expect(of('activity', 'member', false)).toContain('/ee/reviews');
	expect(ids('member', false).flatMap(hrefs)).not.toContain('/ee/oncall');
	// roles: the owner-only item is hidden from an admin
	expect(ids('owner', true, true).flatMap(hrefs)).toContain('/settings/license');
	expect(ids('admin', true, true).flatMap(hrefs)).not.toContain('/settings/license');
	// unlicensed: hidden
	expect(sections(true, { features: ['saml'] }, 'owner').flatMap(hrefs)).not.toContain('/ee/reviews');
});

test('an item of a lacking function stays while something is left of its page', () => {
	const has = (left: string[], role = 'owner') => sections(true, { features: [], left }, role).flatMap(hrefs).includes('/ee/oncall');
	expect(has(['/ee/oncall'])).toBe(true);
	expect(has([])).toBe(false);
});

test('a tab page has no entry, its page lists it', () => {
	const f = { features: ['saml'] };
	const menu = sections(true, f, 'owner');
	expect(menu.flatMap(hrefs)).not.toContain('/settings/sso/saml');
	expect(itemFor(sectionFor(menu, '/settings/sso/saml'), '/settings/sso/saml')?.href).toBe('/settings/sso');
	expect(tabsOf('/settings/sso', f, 'owner').map((i) => i.href)).toEqual(['/settings/sso/saml']);
	expect(tabsOf('/settings/sso', { features: [] }, 'owner')).toEqual([]);
	// left over from a plan that had it
	expect(tabsOf('/settings/sso', { features: [], left: ['/settings/sso/saml'] }, 'owner')).toHaveLength(1);
	expect(tabsOf('/settings/sso', f, 'member')).toEqual([]);
});

// no column comes or goes with the answer or with the last removal: the section is that of the page the menu could show
test('a page that may have something left keeps its section without its entry', () => {
	const none = sections(true, { features: [] }, 'owner');
	const may = sections(true, { features: [], left: ['/ee/oncall'] }, 'owner');
	expect(sectionFor(none, '/ee/oncall').id).toBe('dashboard');
	const s = pageSection(none, may, '/ee/oncall');
	expect(s.id).toBe('settings');
	expect(s).toBe(none.find((x) => x.id === 'settings'));
	expect(hrefs(s)).not.toContain('/ee/oncall');
	expect(pageSection(may, may, '/ee/oncall').id).toBe('settings');
	expect(pageSection(none, may, '/').id).toBe('dashboard');
});

test('an extension item of a core group joins that group', () => {
	const activity = sections(true, { features: ['moderation'] }, 'owner').find((s) => s.id === 'activity')!;
	expect(shape(activity)).toEqual(['Work /sessions', 'Work /requests', 'Work /agents', 'Work /ee/moderation', 'Control /locks', 'Control /audit']);
	expect(activity.items.map((_, i) => groupHeading(activity.items, i)).filter(Boolean)).toEqual(['Work', 'Control']);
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
