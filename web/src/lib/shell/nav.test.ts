import { expect, test, vi } from 'vitest';
import { blockedRedirect, blockedSections, groupHeading, itemFor, menuAddress, navSections as sections, pageSection, roleRedirect, sectionFor, tabsOf, type NavSection, type SectionId } from './nav';

// stand-ins for the EE overlay: every item needs a feature, so the core tests below see none of them
vi.mock('#lib/ext/nav.js', () => ({
	navItems: [
		{ href: '/activity/reviews', label: () => 'Reviews', icon: 'filter_check', feature: 'access_reviews', section: 'activity', group: () => 'Control' },
		{ href: '/ee/oncall', label: () => 'On-call', icon: 'people', feature: 'oncall', section: 'settings', group: () => 'Integrations' },
		{ href: '/activity/moderation', label: () => 'Moderation', icon: 'eye', feature: 'moderation', section: 'activity', group: () => 'Work' },
		{ href: '/instance/extra', label: () => 'Instance item', icon: 'award', feature: 'saml', section: 'instance' },
		{ href: '/instance/license', label: () => 'License', icon: 'key', feature: 'saml', roles: ['owner'], section: 'instance' },
		{ href: '/ee/odd', label: () => 'Odd item', icon: 'award', feature: 'odd', section: 'people', group: () => 'Odd' },
		{ href: '/people/sso/saml', label: () => 'SAML', icon: 'enter', feature: 'saml', roles: ['owner', 'admin'], section: 'people', tabOf: '/people/sso' },
		// a page of managers under no address of the core
		{ href: '/ee/managers', label: () => 'Managers', icon: 'award', feature: 'managers', roles: ['owner', 'admin'], section: 'settings' }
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
		activity: ['Work /activity/sessions', 'Work /activity/requests', 'Work /activity/agents', 'Control /activity/locks', 'Control /activity/audit'],
		resources: ['Infrastructure /resources', 'Infrastructure /resources/presets', 'Infrastructure /resources/gateways', 'Infrastructure /resources/hosts', 'Credentials /resources/secret-stores', 'Credentials /resources/ca'],
		policies: ['Getting access /policies/approvals', 'Getting access /policies/mfa', 'In session /policies/commands', 'In session /policies/paths', 'In session /policies/terminal', 'Advanced /policies/custom'],
		people: ['People /people/members', 'People /people/teams', 'Sign-in /people/sso', 'Sign-in /people/domains'],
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
	expect(shape(byId(false, 'activity'))).toEqual(['Work /activity/sessions', 'Work /activity/requests', 'Work /activity/agents']);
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

test('the address of a page starts with its section', () => {
	const wrong = navSections(true, true).flatMap((s) => s.items.filter((i) => i.href !== `/${s.id}` && !i.href.startsWith(`/${s.id}/`)).map((i) => `${s.id} ${i.href}`));
	expect(wrong).toEqual([]);
});

test('the section follows the longest matching address', () => {
	const at = (path: string) => sectionFor(navSections(true, true), path).id;
	expect(['/settings', '/people/sso', '/people/sso/saml', '/resources/secret-stores', '/resources/ca', '/activity/audit', '/resources/hosts/tokens'].map(at))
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
	expect(hrefs(ext)).toEqual([...instance, '/instance/extra']);
	expect(sections(true, { features: ['saml'] }, 'owner', false).flatMap(hrefs)).not.toContain('/instance/extra');
	expect(sectionFor(navSections(false, true), '/instance/audit').id).toBe('instance');
	expect(sectionFor(sections(true, { features: ['saml'] }, 'owner', true), '/instance/license').id).toBe('instance');
});

test('a blocked organization opens the reason, the own account and the installation', () => {
	for (const open of ['/blocked', '/profile', '/profile/mfa', '/profile/delete/token', '/instance/organizations', '/instance/extra']) expect(blockedRedirect(open), open).toBe('');
	for (const closed of ['/', '/resources', '/profile/keys', '/profile/cli-sessions', '/settings/organization', '/activity/requests', '/instances', '/ee/oncall']) {
		expect(blockedRedirect(closed), closed).toBe('/blocked');
	}
	expect(blockedSections(navSections(true)).map((s) => [s.id, s.href, hrefs(s)])).toEqual([
		['dashboard', '/', []],
		['profile', '/profile', ['/profile', '/profile/mfa']]
	]);
	expect(blockedSections(navSections(false, true)).map((s) => s.id)).toEqual(['dashboard', 'instance', 'profile']);
	expect(sectionFor(blockedSections(navSections(true)), '/blocked').id).toBe('dashboard');
});

test('a member who types the address of a page of managers lands on the dashboard', () => {
	const closed = [
		'/resources', '/resources/7f0c-1', '/resources/gateways/new', '/policies/commands', '/policies/custom', '/people/members', '/people/sso',
		// a tab and a page of an edition
		'/people/sso/saml', '/ee/managers', '/activity/audit', '/activity/locks', '/settings', '/settings/usage', '/settings/organization'
	];
	for (const path of closed) expect(roleRedirect(path, 'member'), path).toBe('/');
	// a role that is not known has no more than a member
	expect(roleRedirect('/people/members', '')).toBe('/');
});

test('a member keeps the pages of the member menu, of no menu and of the installation', () => {
	const open = [
		'/', '/activity/sessions/7f0c-1/live', '/activity/requests', '/activity/agents/runs/7f0c-1', '/profile/links', '/profile/delete/tok', '/blocked',
		// items of an edition that name no role stay open, licensed or not
		'/activity/reviews/7f0c-1', '/activity/moderation',
		// no menu item: what the dashboard and the links of the product open
		'/terminal/db', '/apps/7f0c-1/console', '/apps/authorize', '/mfa/7f0c-1', '/device', '/cli/authorize',
		// guarded by their own layout
		'/instance/organizations',
		// the page says itself that it is for owners and admins: an email leads there, whatever the current organization
		'/settings/support-access'
	];
	for (const path of open) expect(roleRedirect(path, 'member'), path).toBe('');
});

test('owners and admins are led away from no page', () => {
	for (const role of ['owner', 'admin']) {
		for (const path of ['/resources', '/people/members', '/activity/audit', '/settings/organization', '/profile']) expect(roleRedirect(path, role), `${role} ${path}`).toBe('');
	}
});

test('the pages of a resource mark Resources for who has that section', () => {
	const at = (manager: boolean, path: string) => {
		const menu = navSections(manager);
		const section = pageSection(menu, menu, menuAddress(path));
		return [section.id, itemFor(section, menuAddress(path))?.href];
	};
	for (const path of ['/terminal/db', '/apps/7f0c-1/console', '/apps/7f0c-1/open', '/apps/authorize']) {
		expect(at(true, path), path).toEqual(['resources', '/resources']);
		expect(at(false, path), path).toEqual(['dashboard', undefined]);
		// the guard reads the address of the page: a member still opens it
		expect(roleRedirect(path, 'member'), path).toBe('');
	}
	expect(menuAddress('/resources/ca')).toBe('/resources/ca');
	expect(menuAddress('/activity/sessions')).toBe('/activity/sessions');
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
	expect(itemFor(byId(true, 'people'), '/people/sso')?.href).toBe('/people/sso');
	expect(itemFor(byId(true, 'resources'), '/resources/ca')?.href).toBe('/resources/ca');
	expect(itemFor(byId(true, 'settings'), '/settings/audit-export')?.href).toBe('/settings/audit-export');
	expect(itemFor(byId(true, 'resources'), '/resources/secret-stores')?.href).toBe('/resources/secret-stores');
	expect(itemFor(byId(true, 'settings'), '/settings/usage')?.href).toBe('/settings/usage');
	expect(itemFor(byId(true, 'resources'), '/resources/hosts/tokens')?.href).toBe('/resources/hosts');
	expect(itemFor(profile, '/profile/delete/tok')?.href).toBe('/profile');
});

test('unknown path', () => {
	expect(sectionFor(navSections(true), '/nope').id).toBe('dashboard');
});

// should an item sit under the prefix of another section's item, the longest match wins
test('the longest matching item picks the section', () => {
	const s = (id: SectionId, href: string): NavSection => ({ id, label: () => id, icon: 'person', href, items: [{ href, label: () => id, icon: 'person' }] });
	const both = [s('settings', '/settings'), s('instance', '/settings/elsewhere')];
	expect(sectionFor(both, '/settings/elsewhere').id).toBe('instance');
	expect(sectionFor(both, '/settings/usage').id).toBe('settings');
});

test('extension items join their section when licensed', () => {
	const f = { features: ['access_reviews', 'oncall', 'saml'] };
	const ids = (role: string, manager = true, admin = false) => sections(manager, f, role, admin);
	const of = (id: SectionId, role = 'owner', manager = true) => hrefs(ids(role, manager).find((s) => s.id === id)!);
	// an item ends its group
	expect(of('activity')).toEqual(['/activity/sessions', '/activity/requests', '/activity/agents', '/activity/locks', '/activity/audit', '/activity/reviews']);
	expect(of('settings')).toEqual(['/settings', '/settings/usage', '/settings/support-access', '/ee/oncall', '/settings/audit-export', '/settings/organization']);
	// a member gets those of the sections they have
	expect(of('activity', 'member', false)).toContain('/activity/reviews');
	expect(ids('member', false).flatMap(hrefs)).not.toContain('/ee/oncall');
	// roles: the owner-only item is hidden from an admin
	expect(ids('owner', true, true).flatMap(hrefs)).toContain('/instance/license');
	expect(ids('admin', true, true).flatMap(hrefs)).not.toContain('/instance/license');
	// unlicensed: hidden
	expect(sections(true, { features: ['saml'] }, 'owner').flatMap(hrefs)).not.toContain('/activity/reviews');
});

test('an item of a lacking function stays while something is left of its page', () => {
	const has = (left: string[], role = 'owner') => sections(true, { features: [], left }, role).flatMap(hrefs).includes('/ee/oncall');
	expect(has(['/ee/oncall'])).toBe(true);
	expect(has([])).toBe(false);
});

test('a tab page has no entry, its page lists it', () => {
	const f = { features: ['saml'] };
	const menu = sections(true, f, 'owner');
	expect(menu.flatMap(hrefs)).not.toContain('/people/sso/saml');
	expect(itemFor(sectionFor(menu, '/people/sso/saml'), '/people/sso/saml')?.href).toBe('/people/sso');
	expect(tabsOf('/people/sso', f, 'owner').map((i) => i.href)).toEqual(['/people/sso/saml']);
	expect(tabsOf('/people/sso', { features: [] }, 'owner')).toEqual([]);
	// left over from a plan that had it
	expect(tabsOf('/people/sso', { features: [], left: ['/people/sso/saml'] }, 'owner')).toHaveLength(1);
	expect(tabsOf('/people/sso', f, 'member')).toEqual([]);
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
	expect(shape(activity)).toEqual(['Work /activity/sessions', 'Work /activity/requests', 'Work /activity/agents', 'Work /activity/moderation', 'Control /activity/locks', 'Control /activity/audit']);
	expect(activity.items.map((_, i) => groupHeading(activity.items, i)).filter(Boolean)).toEqual(['Work', 'Control']);
});

test('every menu item has its own icon across all sections', () => {
	const items = navSections(true, true).flatMap((s) => s.items);
	const repeats = items.filter((it, i) => items.findIndex((x) => x.icon === it.icon) !== i).map((it) => `${it.icon} ${it.href}`);
	expect(items.length).toBeGreaterThan(20);
	expect(repeats).toEqual([]);
});

// menu pages that have no empty state; any other menu page must have one
const withoutEmptyState = ['/resources/ca', '/settings', '/settings/organization', '/profile', '/instance/settings', '/instance/users'];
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
