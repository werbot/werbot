import type { ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
import { resolveIcon } from '#lib/ui/icons.js';
import type { IconName } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';

// Logos of products, outline icons of the set and of resources/ for the rest.
const FALLBACK: IconName = 'powerplug';

const categories: Record<string, IconName> = {
	servers: 'resources/rack',
	databases: 'resources/database',
	applications: 'resources/window',
	desktops: 'mobile_code',
	containers: 'resources/container',
	clouds: 'cloud'
};

const typeIcons: Record<string, IconName> = {
	ssh: 'resources/terminal',
	telnet: 'keyboard',
	// a stream that goes both ways, and datagrams that are sent off
	tcp: 'arrows/arrow_swap_sm-turn',
	udp: 'send',
	postgres: 'brands/postgresql',
	mysql: 'brands/mysql',
	mongodb: 'brands/mongodb',
	redis: 'brands/redis',
	elasticsearch: 'brands/elasticsearch',
	kubernetes: 'brands/kubernetes',
	mcp: 'brands/modelcontextprotocol',
	site: 'resources/window',
	gcp_console: 'brands/googlecloud',
	// the set of logos has no Azure
	azure_portal: 'cloud'
};

/** preset_id of a built-in preset is "builtin:<name>": a resource names it in config.preset, not in preset_id. */
export const BUILTIN = 'builtin:';

// built-in application presets come from the server without an icon
const presetIcons: Record<string, IconName> = {
	grafana: 'brands/grafana',
	'grafana-oauth': 'brands/grafana',
	'grafana-proxy': 'brands/grafana',
	kibana: 'brands/kibana',
	'opensearch-dashboards': 'brands/opensearch',
	// the logos of Jenkins and NetBox want the text of their licences shipped: icons of the set
	jenkins: 'workflow_journey',
	gitea: 'brands/gitea',
	sonarqube: 'brands/sonarqube',
	pgadmin: 'brands/postgresql',
	netbox: 'hub',
	portainer: 'brands/portainer',
	'portainer-oidc': 'brands/portainer',
	rancher: 'brands/rancher',
	'rancher-oidc': 'brands/rancher',
	argocd: 'brands/argo',
	harbor: 'brands/harbor',
	proxmox: 'brands/proxmox',
	prometheus: 'brands/prometheus',
	headlamp: 'brands/headlamp',
	digitalocean: 'brands/digitalocean',
	hetzner: 'brands/hetzner'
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

const typeNames: Record<string, () => string> = {
	ssh: m.resources_type_ssh,
	telnet: m.resources_type_telnet,
	tcp: m.resources_type_tcp,
	udp: m.resources_type_udp,
	postgres: m.resources_type_postgres,
	mysql: m.resources_type_mysql,
	mongodb: m.resources_type_mongodb,
	redis: m.resources_type_redis,
	elasticsearch: m.resources_type_elasticsearch,
	kubernetes: m.resources_type_kubernetes,
	mcp: m.resources_type_mcp,
	site: m.resources_type_site,
	gcp_console: m.resources_type_gcp_console,
	azure_portal: m.resources_type_azure_portal
};

/** Display name of a type for a person; an unknown one shows its raw name. Where a person types the value, it stays raw. */
export const typeLabel = (type: string) => typeNames[type]?.() ?? type;
