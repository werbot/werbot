import type { Resource, ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
import { m } from '#lib/paraglide/messages.js';
import type { IconName } from '#lib/ui/index.js';
import { BUILTIN, resourceTypeIcon, typeIcon, typeLabel } from './icons.js';

/** Fills {host} and {port} in a preset launch hint; the result is shown as text only. */
export const launchHint = (hint: string, host: string, port: number) => hint.replaceAll('{host}', host).replaceAll('{port}', String(port));

/** The first port of a tcp or udp resource config JSON; 0 when it has none. */
export function firstPort(configJson: string): number {
	try {
		return Number(JSON.parse(configJson)?.ports?.[0]?.port) || 0;
	} catch {
		return 0;
	}
}

export const isBuiltinPreset = (t: Pick<ResourceType, 'presetId'>) => t.presetId.startsWith(BUILTIN);

/** Tells types apart: an organization preset may have the name of a built-in one. */
export const typeKey = (t: Pick<ResourceType, 'name' | 'presetId'>) => t.presetId || t.name;

/** What a new site resource of a built-in preset starts with: the preset's name and its upstream, to complete with a host
 * (http for a preset on port 80, https otherwise). */
export function presetDefaults(t: ResourceType) {
	if (!isBuiltinPreset(t)) return { preset: '', upstream: '' };
	const port = t.defaultPorts[0]?.port;
	return { preset: t.name, upstream: t.sitePreset?.upstream || `${port === 80 ? 'http' : 'https'}://:${port}` };
}

// the connection types that the design orders within their category; the others keep the order the server sends, by name
const designOrder = ['site', 'mcp', 'postgres', 'mysql', 'mongodb', 'redis', 'elasticsearch', 'gcp_console', 'azure_portal'];
const rank = (t: ResourceType) => designOrder.indexOf(t.name) + 1 || designOrder.length + 1;

/** The tiles of one category in groups: connection types, built-in presets, presets of the organization. A group without tiles is left out. */
export function tileGroups(types: ResourceType[]) {
	const tile = (t: ResourceType) => ({ value: typeKey(t), label: t.displayName || typeLabel(t.name), icon: resourceTypeIcon(t) });
	return [
		{ label: m.resources_group_types(), types: types.filter((t) => !t.presetId).sort((a, b) => rank(a) - rank(b)) },
		{ label: m.resources_group_products(), types: types.filter(isBuiltinPreset) },
		{ label: m.resources_group_presets(), types: types.filter((t) => t.presetId && !isBuiltinPreset(t)) }
	]
		.filter((g) => g.types.length)
		.map((g) => ({ label: g.label, tiles: g.types.map(tile) }));
}

function configPreset(configJson: string): string {
	try {
		return String(JSON.parse(configJson)?.preset ?? '');
	} catch {
		return '';
	}
}

/** The preset a resource was made from: the built-in one its site config names, else its organization preset. */
export function presetOf(types: ResourceType[], r: Pick<Resource, 'type' | 'presetId' | 'configJson'>): ResourceType | undefined {
	const name = r.type === 'site' ? configPreset(r.configJson) : '';
	const id = name ? BUILTIN + name : r.presetId;
	return id ? types.find((t) => t.presetId === id) : undefined;
}

// PresetInfo carries neither of the next two; presets.test.ts holds them to the server's catalogue.
/** The classes that need an approval, by preset name. */
export const approvalClasses: Record<string, string[]> = {
	digitalocean: ['destructive', 'opaque'],
	hetzner: ['destructive', 'secrets', 'opaque']
};
/** Presets that map roles to any string: their role list is empty, like that of a preset without roles. */
export const anyRole: readonly string[] = ['argocd', 'grafana-oauth', 'harbor', 'netbox', 'opensearch-dashboards', 'portainer-oidc', 'rancher-oidc'];

/** The icon of a resource: that of the preset it was made from, else that of its type. A site names its built-in preset
 * in its config; an organization's preset is found only with the list of types. */
export function resourceIcon(r: Pick<Resource, 'type' | 'presetId' | 'configJson'>, types: ResourceType[] = []): IconName {
	const name = r.type === 'site' ? configPreset(r.configJson) : '';
	const preset = name ? { name, baseType: r.type, icon: '', presetId: BUILTIN + name } : presetOf(types, r);
	return preset ? resourceTypeIcon(preset) : typeIcon(r.type);
}

/** "command  # file: script" (a client that needs a script): the two apart, so that the command copies alone. */
export function splitHint(hint: string): { command: string; file: string; script: string } {
	const found = /^(.*?)\s+#\s+(\S+):\s+(.*)$/.exec(hint);
	return found ? { command: found[1], file: found[2], script: found[3] } : { command: hint, file: '', script: '' };
}

/** The preset's origin when upstream names another scheme or host than it does; '' otherwise. */
export function otherAddress(upstream: string, fixed: string): string {
	try {
		const [entered, preset] = [new URL(upstream), new URL(fixed)];
		return entered.protocol === preset.protocol && entered.host === preset.host ? '' : preset.origin;
	} catch {
		return '';
	}
}

/** The credential kind a form starts with: the preset's when the type takes it, else the type's first. */
export function preferredKind(kinds: readonly string[], preset: ResourceType | undefined): string {
	const kind = preset?.sitePreset?.credentialKind;
	return kind && kinds.includes(kind) ? kind : (kinds[0] ?? '');
}

/** The example of a headers credential, with the header names of a preset when it has them. */
export const headersPlaceholder = (names: readonly string[]) =>
	names.length ? JSON.stringify(Object.fromEntries(names.map((n) => [n, '…']))) : '{"X-Api-Key": "…"}';
