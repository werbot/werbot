import type { IconName } from '#lib/ui/index.js';
import * as m from '#lib/paraglide/messages.js';
import { navItems } from '#lib/ext/nav.js';
import { visible } from '#lib/features.js';
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';
import type { Leftover } from './removal.js';

export type SectionId = 'dashboard' | 'activity' | 'resources' | 'policies' | 'people' | 'settings' | 'instance' | 'profile';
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
	/** what is left of the item's function when the plan lacks it: the item stays while there is something (./leftovers) */
	leftover?: () => Promise<Leftover[]>;
	/** what is left is the user's own: every role that sees the item is asked, not only an owner or admin */
	ownLeftover?: boolean;
	/** the page itself tells a role that does not see the item what it may do there: its address stays open to every role */
	ownView?: boolean;
	/** the page is a tab of the page at this address and has no entry in the column */
	tabOf?: string;
}
/** an item of an edition with modules (#lib/ext/nav): it names the section it joins */
export type ExtItem = NavItem & { section: SectionId };
export interface NavSection {
	id: SectionId;
	label: () => string;
	icon: IconName;
	href: string;
	items: NavItem[];
}

interface Group {
	label?: () => string;
	items: NavItem[];
}

/**
 * the menu of a user: role is owner, admin or member; extension items (#lib/ext) show where features and role allow;
 * the instance section is an instance admin's, whatever the role in the organization
 */
export function navSections(manager: boolean, features: Pick<GetFeaturesResponse, 'features'> & { left?: string[] }, role: string, instanceAdmin = false): NavSection[] {
	const ext = navItems.filter((i) => !i.tabOf && visible(i, features, role));
	// groups show in the order declared here: an extension item ends the group of its text, one of no declared group ends the section
	const section = (id: SectionId, label: () => string, icon: IconName, groups: Group[]): NavSection => {
		const own = ext.filter((i) => i.section === id);
		const declared = groups.map((g) => g.label?.());
		const items = [
			...groups.flatMap((g) => [...g.items.map((i) => ({ ...i, group: g.label })), ...own.filter((i) => i.group?.() === g.label?.())]),
			...own.filter((i) => !declared.includes(i.group?.()))
		];
		return { id, label, icon, href: items[0]?.href ?? '/', items };
	};
	return [
		section('dashboard', m.nav_dashboard, 'grid_view', []),
		section('activity', m.nav_activity, 'activity', [
			{
				label: m.nav_group_work,
				items: [
					{ href: '/activity/sessions', label: m.nav_sessions, icon: 'history' },
					{ href: '/activity/requests', label: m.nav_requests, icon: 'front_hand' },
					{ href: '/activity/agents', label: m.nav_agents, icon: 'sparkle' }
				]
			},
			{
				label: m.nav_group_control,
				items: manager
					? [
							{ href: '/activity/locks', label: m.nav_locks, icon: 'lock' },
							{ href: '/activity/audit', label: m.nav_audit, icon: 'report_detailed' }
						]
					: []
			}
		]),
		...(manager
			? [
					section('resources', m.nav_resources, 'desktop', [
						{
							label: m.nav_group_infrastructure,
							items: [
								{ href: '/resources', label: m.nav_resources, icon: 'desktop' },
								{ href: '/resources/presets', label: m.nav_presets, icon: 'storage' },
								{ href: '/resources/gateways', label: m.nav_gateways, icon: 'hub' },
								{ href: '/resources/hosts', label: m.nav_hosts, icon: 'security_ip' }
							]
						},
						{
							label: m.nav_group_credentials,
							items: [
								{ href: '/resources/secret-stores', label: m.secretstores_title, icon: 'lock-fill' },
								{ href: '/resources/ca', label: m.ca_title, icon: 'locker' }
							]
						}
					]),
					section('policies', m.nav_policies, 'list_alt', [
						{
							label: m.nav_group_getting_access,
							items: [
								{ href: '/policies/approvals', label: m.nav_approval_policies, icon: 'filter_check' },
								{ href: '/policies/mfa', label: m.nav_policies_mfa, icon: 'mobile_code' }
							]
						},
						{
							label: m.nav_group_in_session,
							items: [
								{ href: '/policies/commands', label: m.nav_policies_commands, icon: 'editor/checklist' },
								{ href: '/policies/paths', label: m.nav_policies_paths, icon: 'folder-open' },
								{ href: '/policies/terminal', label: m.nav_policies_terminal, icon: 'keyboard' }
							]
						},
						{ label: m.nav_group_advanced, items: [{ href: '/policies/custom', label: m.nav_policies_custom, icon: 'editor/code' }] }
					]),
					section('people', m.nav_people, 'people', [
						{
							label: m.nav_group_people,
							items: [
								{ href: '/people/members', label: m.nav_members, icon: 'people' },
								{ href: '/people/teams', label: m.nav_teams, icon: 'workspace' }
							]
						},
						{
							label: m.nav_group_sign_in,
							items: [
								{ href: '/people/sso', label: m.nav_sso, icon: 'enter' },
								{ href: '/people/domains', label: m.domains_title, icon: 'globe' }
							]
						}
					]),
					section('settings', m.nav_settings, 'gear', [
						{
							label: m.nav_group_general,
							items: [
								{ href: '/settings', label: m.nav_group_general, icon: 'gear' },
								{ href: '/settings/usage', label: m.settings_usage_title, icon: 'bar_chart' },
								{ href: '/settings/support-access', label: m.support_access_title, icon: 'support', ownView: true }
							]
						},
						{ label: m.nav_group_integrations, items: [] },
						{
							label: m.nav_group_data,
							items: [
								{ href: '/settings/audit-export', label: m.audit_export_title, icon: 'output' },
								{ href: '/settings/organization', label: m.orgdata_title, icon: 'cloud' }
							]
						}
					])
				]
			: []),
		...(instanceAdmin
			? [
					section('instance', m.instance_title, 'roles/super_admin-empty', [
						{
							items: [
								{ href: '/instance/organizations', label: m.instance_orgs_title, icon: 'office' },
								{ href: '/instance/settings', label: m.instance_settings_title, icon: 'workspace_add' },
								{ href: '/instance/audit', label: m.instance_audit_title, icon: 'notepad' },
								{ href: '/instance/users', label: m.instance_users_title, icon: 'person_remove' },
								{ href: '/instance/support-access', label: m.support_access_mine, icon: 'support_email' }
							]
						}
					])
				]
			: []),
		section('profile', m.nav_profile, 'person', [
			{
				items: [
					{ href: '/profile', label: m.nav_account, icon: 'person' },
					{ href: '/profile/keys', label: m.nav_keys, icon: 'key' },
					{ href: '/profile/mfa', label: m.nav_mfa, icon: 'security' },
					{ href: '/profile/cli-sessions', label: m.cli_sessions_title, icon: 'laptop' }
				]
			}
		])
	];
}

/** the tab pages of the page at href that features and role allow */
export function tabsOf(href: string, features: Pick<GetFeaturesResponse, 'features'> & { left?: string[] }, role: string): NavItem[] {
	return navItems.filter((i) => i.tabOf === href && visible(i, features, role));
}

// what a blocked organization still opens (internal/orglife/gateclass.go): why it is, the own account and the second factor
const BLOCKED_PAGE = '/blocked';
const openPages = ['/profile', '/profile/mfa'];
const openTrees = [BLOCKED_PAGE, '/instance', '/profile/delete'];

/**
 * where a page of a blocked organization leads instead, '' when it stays open; the pages of the installation, all below
 * /instance, those of an edition too, are guarded by themselves
 */
export function blockedRedirect(pathname: string): string {
	return openPages.includes(pathname) || openTrees.some((href) => matches(pathname, href)) ? '' : BLOCKED_PAGE;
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

/** a click that follows the link in this tab: one with a modifier key opens it elsewhere and leaves this page alone */
export const opensHere = (e: MouseEvent) => !(e.ctrlKey || e.metaKey || e.shiftKey || e.altKey);

const matches = (pathname: string, href: string) => pathname === href || pathname.startsWith(href + '/');

export function itemFor(section: Pick<NavSection, 'items'>, pathname: string): NavItem | undefined {
	return section.items
		.filter((i) => matches(pathname, i.href))
		.sort((a, b) => b.href.length - a.href.length)[0];
}

// the pages of one resource that stand outside /resources: its terminal, and its application with its sign-in
const resourcePages = ['/terminal/', '/apps/'];

/**
 * the address that places a page in the menu: a page of a resource is marked as Resources by who has that section. Only
 * for the marks: roleRedirect reads the address of the page itself, so a member keeps these pages
 */
export const menuAddress = (pathname: string) => (resourcePages.some((p) => pathname.startsWith(p)) ? '/resources' : pathname);

/** the section of the longest matching item: should an item sit under the prefix of another section's item, its own section wins */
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

/**
 * where the address of a page leads a role that has no entry for it: the dashboard, '' when it stays open. Only the role
 * counts, not the license, so what is left of a lacking function stays with those who see it. A page of no menu item is
 * open; the pages of the installation are guarded by their own layout
 */
export function roleRedirect(pathname: string, role: string): string {
	if (role === 'owner' || role === 'admin') return '';
	const none = { features: [] };
	const items = (manager: boolean, as: string) => navSections(manager, none, as).flatMap((s) => s.items);
	const item = itemFor({ items: [...items(true, 'owner'), ...navItems] }, pathname);
	if (!item || item.ownView) return '';
	const own = [...items(false, role), ...navItems.filter((i) => visible({ roles: i.roles }, none, role))];
	return own.some((i) => i.href === item.href) ? '' : '/';
}
