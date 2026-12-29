import type { IconName } from '#lib/ui/index.js';
import * as m from '#lib/paraglide/messages.js';
import { navItems } from '#lib/ext/nav.js';
import { settingsSections } from '#lib/ext/settings.js';
import { visible } from '#lib/features.js';
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';
import type { Leftover } from './removal.js';

export type SectionId = 'dashboard' | 'access' | 'organization' | 'instance' | 'profile';
export interface NavItem {
	href: string;
	label: () => string;
	icon: IconName;
	/** the subheading the item sits under in the context column */
	group?: () => string;
	/** the license feature the item needs, or a list of which any one will do (#lib/features visible) */
	feature?: string | string[];
	/** the roles that see the item; empty: every role */
	roles?: Array<'owner' | 'admin' | 'member'>;
	/** extension items only: the section the item joins; default access */
	section?: SectionId;
	/** what is left of the item's function when the plan lacks it: the item stays while there is something (./leftovers) */
	leftover?: () => Promise<Leftover[]>;
	/** what is left is the user's own: every role that sees the item is asked, not only an owner or admin */
	ownLeftover?: boolean;
}
export interface NavSection {
	id: SectionId;
	label: () => string;
	icon: IconName;
	href: string;
	items: NavItem[];
}

/** items with the groups kept together, in the order each group first appears: an extension item joins its core group */
function byGroup(items: NavItem[]): NavItem[] {
	const groups = new Map<string | undefined, NavItem[]>();
	for (const i of items) {
		const g = i.group?.();
		groups.set(g, [...(groups.get(g) ?? []), i]);
	}
	return [...groups.values()].flat();
}

const section = (id: SectionId, label: () => string, icon: IconName, items: NavItem[]): NavSection => {
	const grouped = byGroup(items);
	return { id, label, icon, href: grouped[0]?.href ?? '/', items: grouped };
};

/**
 * the menu of a user: role is owner, admin or member; extension items (#lib/ext) show where features and role allow;
 * the instance section is an instance admin's, whatever the role in the organization
 */
export function navSections(manager: boolean, features: Pick<GetFeaturesResponse, 'features'> & { left?: string[] }, role: string, instanceAdmin = false): NavSection[] {
	const ext = navItems.filter((i) => visible(i, features, role));
	const extIn = (id: SectionId) => ext.filter((i) => (i.section ?? 'access') === id);
	const settingsExt = settingsSections.filter((i) => visible(i, features, role)).map((i) => ({ ...i, group: i.group ?? m.nav_group_security }));
	const infra = m.nav_group_infrastructure;
	const activity = m.nav_group_activity;
	const policies = m.nav_group_policies;
	const access: NavItem[] = [
		...(manager
			? [
					{ href: '/resources', label: m.nav_resources, icon: 'desktop' as const, group: infra },
					{ href: '/resources/presets', label: m.nav_presets, icon: 'storage' as const, group: infra },
					{ href: '/gateways', label: m.nav_gateways, icon: 'hub' as const, group: infra },
					{ href: '/hosts', label: m.nav_hosts, icon: 'security_ip' as const, group: infra }
				]
			: []),
		{ href: '/sessions', label: m.nav_sessions, icon: 'history', group: activity },
		{ href: '/requests', label: m.nav_requests, icon: 'front_hand', group: activity },
		{ href: '/agents', label: m.nav_agents, icon: 'sparkle', group: activity },
		...(manager
			? [
					{ href: '/locks', label: m.nav_locks, icon: 'lock' as const, group: activity },
					{ href: '/policies/approvals', label: m.nav_approval_policies, icon: 'filter_check' as const, group: policies },
					{ href: '/policies/commands', label: m.nav_policies_commands, icon: 'editor/checklist' as const, group: policies },
					{ href: '/policies/paths', label: m.nav_policies_paths, icon: 'folder-open' as const, group: policies },
					{ href: '/policies/terminal', label: m.nav_policies_terminal, icon: 'keyboard' as const, group: policies },
					{ href: '/policies/mfa', label: m.nav_policies_mfa, icon: 'mobile_code' as const, group: policies },
					{ href: '/policies/custom', label: m.nav_policies_custom, icon: 'editor/code' as const, group: policies }
				]
			: []),
		...extIn('access')
	];
	return [
		section('dashboard', m.nav_dashboard, 'grid_view', []),
		section('access', m.nav_access, 'desktop', access),
		...(manager
			? [
					section('organization', m.nav_organization, 'people', [
						{ href: '/members', label: m.nav_members, icon: 'people', group: m.nav_group_people },
						{ href: '/teams', label: m.nav_teams, icon: 'workspace', group: m.nav_group_people },
						{ href: '/settings/sso', label: m.nav_sso, icon: 'enter', group: m.nav_group_security },
						{ href: '/settings/domains', label: m.domains_title, icon: 'globe', group: m.nav_group_security },
						{ href: '/settings/support-access', label: m.support_access_title, icon: 'support', group: m.nav_group_security },
						{ href: '/settings/ca', label: m.ca_title, icon: 'locker', group: m.nav_group_security },
						{ href: '/settings/audit-export', label: m.audit_export_title, icon: 'output', group: m.nav_group_security },
						{ href: '/settings/secret-stores', label: m.secretstores_title, icon: 'lock-fill', group: m.nav_group_security },
						{ href: '/audit', label: m.nav_audit, icon: 'report_detailed', group: m.nav_group_security },
						...settingsExt,
						{ href: '/settings/organization', label: m.orgdata_title, icon: 'cloud', group: m.nav_group_general },
						{ href: '/settings/usage', label: m.settings_usage_title, icon: 'bar_chart', group: m.nav_group_general },
						{ href: '/settings', label: m.nav_settings, icon: 'gear', group: m.nav_group_general },
						...extIn('organization')
					])
				]
			: []),
		...(instanceAdmin
			? [
					section('instance', m.instance_title, 'roles/super_admin-empty', [
						{ href: '/instance/organizations', label: m.instance_orgs_title, icon: 'office' },
						{ href: '/instance/settings', label: m.instance_settings_title, icon: 'workspace_add' },
						{ href: '/instance/audit', label: m.instance_audit_title, icon: 'notepad' },
						{ href: '/instance/users', label: m.instance_users_title, icon: 'person_remove' },
						{ href: '/instance/support-access', label: m.support_access_mine, icon: 'support_email' },
						...extIn('instance')
					])
				]
			: []),
		section('profile', m.nav_profile, 'person', [
			{ href: '/profile', label: m.nav_account, icon: 'person' },
			{ href: '/profile/keys', label: m.nav_keys, icon: 'key' },
			{ href: '/profile/mfa', label: m.nav_mfa, icon: 'security' },
			{ href: '/profile/cli-sessions', label: m.cli_sessions_title, icon: 'laptop' },
			...extIn('profile')
		])
	];
}

// what a blocked organization still opens (internal/orglife/gateclass.go): why it is, the own account and the second factor
const BLOCKED_PAGE = '/blocked';
const openPages = ['/profile', '/profile/mfa'];
const openTrees = [BLOCKED_PAGE, '/instance', '/profile/delete'];

/**
 * where a page of a blocked organization leads instead, '' when it stays open; the pages of the installation, those of an
 * edition too, are guarded by themselves
 */
export function blockedRedirect(pathname: string): string {
	const instance = navItems.filter((i) => i.section === 'instance').map((i) => i.href);
	return openPages.includes(pathname) || [...openTrees, ...instance].some((href) => matches(pathname, href)) ? '' : BLOCKED_PAGE;
}

/** the menu in a blocked organization: the pages that it still opens, and the dashboard, which leads to the reason */
export function blockedSections(sections: NavSection[]): NavSection[] {
	return sections
		.map((s) => {
			const items = s.items.filter((i) => !blockedRedirect(i.href));
			return { ...s, items, href: items[0]?.href ?? '/' };
		})
		.filter((s) => s.id === 'dashboard' || s.items.length > 0);
}

/** the group subheading to show before item i: only where the group changes, and only in a column with more than one group */
export function groupHeading(items: NavItem[], i: number): string {
	const label = items[i].group?.();
	const groups = new Set(items.map((it) => it.group?.()));
	if (!label || groups.size < 2) return '';
	return i === 0 || items[i - 1].group?.() !== label ? label : '';
}

const matches = (pathname: string, href: string) => pathname === href || pathname.startsWith(href + '/');

export function itemFor(section: NavSection, pathname: string): NavItem | undefined {
	return section.items
		.filter((i) => matches(pathname, i.href))
		.sort((a, b) => b.href.length - a.href.length)[0];
}

/** the section of the longest matching item: an extension page under another section's prefix (EE /settings/license) opens its own section */
export function sectionFor(sections: NavSection[], pathname: string): NavSection {
	const depth = (s: NavSection) => itemFor(s, pathname)?.href.length ?? 0;
	return sections.reduce((best, s) => (depth(s) > depth(best) ? s : best), sections[0]);
}

/**
 * the section a page opens: `may` is the menu with every page that can join it (leftovers.mayBeLeft), so a page of a
 * lacking function has its column before anything is known to be left and keeps it after the last removal
 */
export function pageSection(sections: NavSection[], may: NavSection[], pathname: string): NavSection {
	const { id } = sectionFor(may, pathname);
	return sections.find((s) => s.id === id) ?? sections[0];
}
