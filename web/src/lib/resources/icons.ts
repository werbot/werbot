import type { ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
import { resolveIcon } from '#lib/ui/icons.js';
import type { IconName } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';

// Registry icons for now: swap the values here when the dedicated icons land.
const FALLBACK: IconName = 'powerplug';

const categories: Record<string, IconName> = {
	servers: 'desktop',
	databases: 'storage',
	applications: 'globe',
	desktops: 'mobile_code',
	containers: 'add_box',
	clouds: 'cloud'
};

const typeIcons: Record<string, IconName> = {
	ssh: 'editor/code_block',
	tcp: 'link',
	telnet: 'editor/code',
	postgres: 'storage',
	mysql: 'storage',
	redis: 'storage',
	mongodb: 'storage',
	elasticsearch: 'storage',
	udp: 'link_alt',
	kubernetes: 'workflow_group'
};

/** preset_id of a built-in preset is "builtin:<name>": a resource names it in config.preset, not in preset_id. */
export const BUILTIN = 'builtin:';

// built-in application presets come from the server without an icon
const presetIcons: Record<string, IconName> = {
	grafana: 'bar_chart',
	'grafana-oauth': 'bar_chart-solid',
	'grafana-proxy': 'report_bar_chart',
	kibana: 'report_pie_chart',
	'opensearch-dashboards': 'search',
	jenkins: 'workflow_journey',
	gitea: 'dependence',
	sonarqube: 'bug',
	pgadmin: 'table',
	netbox: 'hub',
	portainer: 'add_box',
	'portainer-oidc': 'add_box-solid',
	rancher: 'grid_view',
	'rancher-oidc': 'grid_view-solid',
	argocd: 'repeat',
	harbor: 'archive',
	proxmox: 'external_drive',
	prometheus: 'flame',
	headlamp: 'light_mode',
	digitalocean: 'editor/paint_drop',
	hetzner: 'module'
};

export const categoryIcon = (category: string): IconName => categories[category] ?? FALLBACK;
export const typeIcon = (type: string): IconName => typeIcons[type] ?? FALLBACK;

/** A preset names a registry icon; a built-in one has its own here; anything unknown shows its base type's icon. */
export function resourceTypeIcon(t: Pick<ResourceType, 'name' | 'baseType' | 'icon'> & { presetId?: string }): IconName {
	if (t.icon && resolveIcon(t.icon)) return t.icon;
	return (t.presetId?.startsWith(BUILTIN) && presetIcons[t.name]) || typeIcon(t.baseType || t.name);
}

/** Types grouped by category, categories in first-seen order. */
export function groupTypes(types: ResourceType[]): { category: string; types: ResourceType[] }[] {
	const groups = new Map<string, ResourceType[]>();
	for (const t of types) groups.set(t.category, [...(groups.get(t.category) ?? []), t]);
	return [...groups].map(([category, types]) => ({ category, types }));
}

const categoryNames: Record<string, () => string> = {
	servers: m.resources_category_servers,
	databases: m.resources_category_databases,
	applications: m.resources_category_applications,
	desktops: m.resources_category_desktops,
	containers: m.resources_category_containers,
	clouds: m.resources_category_clouds
};

/** Display name of a category; an unknown one shows its raw name. */
export const categoryLabel = (category: string) => categoryNames[category]?.() ?? category;
