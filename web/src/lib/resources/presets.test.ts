import { readdirSync, readFileSync } from 'node:fs';
import { expect, test } from 'vitest';
import { resolveIcon } from '#lib/ui/icons.js';
import { m } from '#lib/paraglide/messages.js';
import type { ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
import { groupTypes, resourceTypeIcon, typeIcon } from './icons.js';
import {
	anyRole,
	approvalClasses,
	firstPort,
	headersPlaceholder,
	isBuiltinPreset,
	launchHint,
	otherAddress,
	preferredKind,
	presetDefaults,
	presetOf,
	resourceIcon,
	splitHint,
	tileGroups
} from './presets.js';

test('launchHint fills {host} and {port}, every occurrence', () => {
	expect(launchHint('psql -h {host} -p {port}', '127.0.0.1', 5432)).toBe('psql -h 127.0.0.1 -p 5432');
	expect(launchHint('{host}:{port} {host}', 'h', 1)).toBe('h:1 h');
});

test('launchHint without placeholders is returned as is, markup stays text', () => {
	expect(launchHint('redis-cli', '127.0.0.1', 6379)).toBe('redis-cli');
	expect(launchHint('<b>{host}</b>', 'h', 1)).toBe('<b>h</b>');
});

test('a preset sits in its category group next to builtin types', () => {
	const t = (name: string, category: string) => ({ name, category }) as ResourceType;
	const groups = groupTypes([t('ssh', 'servers'), t('tcp', 'servers'), t('postgres', 'databases')]);
	expect(groups.find((g) => g.category === 'databases')?.types.map((x) => x.name)).toEqual(['postgres']);
});

test('resourceTypeIcon uses a registry icon of the preset and falls back to its base type', () => {
	const t = (v: Partial<ResourceType>) => v as ResourceType;
	expect(resourceTypeIcon(t({ name: 'tcp', icon: '' }))).toBe(typeIcon('tcp'));
	expect(resourceTypeIcon(t({ name: 'pg', baseType: 'tcp', icon: 'storage' }))).toBe('storage');
	expect(resourceTypeIcon(t({ name: 'pg', baseType: 'udp', icon: 'no-such-icon' }))).toBe(typeIcon('udp'));
	expect(resourceTypeIcon(t({ name: 'pg', baseType: 'tcp', icon: '<img>' }))).toBe(typeIcon('tcp'));
});

test('firstPort reads the first range of a config and tolerates bad JSON', () => {
	expect(firstPort('{"host":"h","ports":[{"port":5432},{"port":8000,"endPort":8100}]}')).toBe(5432);
	expect(firstPort('{"host":"h"}')).toBe(0);
	expect(firstPort('nope')).toBe(0);
});

const builtin = (name: string, info: object = {}, v: object = {}) =>
	({ name, presetId: `builtin:${name}`, baseType: 'site', category: 'applications', icon: '', defaultPorts: [{ port: 3000 }], sitePreset: { upstream: '', ...info }, ...v }) as unknown as ResourceType;
const orgPreset = { name: 'grafana', displayName: '', presetId: '0192a0c4-0000-7000-8000-000000000001', baseType: 'tcp', icon: '' } as ResourceType;

test('a built-in preset is told apart by its id, not its name', () => {
	expect(isBuiltinPreset(builtin('grafana'))).toBe(true);
	expect(isBuiltinPreset(orgPreset)).toBe(false);
	expect(isBuiltinPreset({ presetId: '' })).toBe(false);
});

test('presetDefaults prefills a built-in preset and nothing for the plain site type', () => {
	const cloud = builtin('digitalocean', { upstream: 'https://api.digitalocean.com' });
	expect(presetDefaults(cloud)).toEqual({ preset: 'digitalocean', upstream: 'https://api.digitalocean.com' });
	expect(presetDefaults(builtin('gitea')).upstream).toBe('https://:3000');
	// https on port 80 never works
	expect(presetDefaults(builtin('pgadmin', {}, { defaultPorts: [{ port: 80 }] })).upstream).toBe('http://:80');
	expect(presetDefaults({ name: 'site', presetId: '' } as ResourceType)).toEqual({ preset: '', upstream: '' });
});

const type = (name: string) => ({ name, displayName: '', presetId: '', baseType: '', icon: '' }) as ResourceType;

test('the tiles of a category come in groups: connection types, products, presets of the organization', () => {
	const groups = tileGroups([builtin('grafana', {}, { displayName: 'Grafana' }), orgPreset, type('site'), builtin('gitea'), type('mcp')]);
	expect(groups.map((g) => [g.label, g.tiles.map((t) => t.value)])).toEqual([
		[m.resources_group_types(), ['site', 'mcp']],
		[m.resources_group_products(), ['builtin:grafana', 'builtin:gitea']],
		[m.resources_group_presets(), [orgPreset.presetId]]
	]);
	// a name clash needs no hint: the group tells the two apart
	expect(groups[1].tiles[0]).toEqual({ value: 'builtin:grafana', label: 'Grafana', icon: resourceTypeIcon(builtin('grafana')) });
});

test('a group without tiles is left out', () => {
	expect(tileGroups([type('ssh')]).map((g) => g.label)).toEqual([m.resources_group_types()]);
	expect(tileGroups([])).toEqual([]);
});

test('a tile names its type for a person; a display name of the server wins', () => {
	const tiles = tileGroups([type('mcp'), type('gcp_console'), type('mainframe')])[0].tiles;
	expect(tiles.map((t) => [t.value, t.label])).toEqual([
		['mcp', 'MCP server'],
		['gcp_console', 'Google Cloud'],
		['mainframe', 'mainframe']
	]);
	expect(tileGroups([{ ...type('ssh'), displayName: 'Shell' } as ResourceType])[0].tiles[0].label).toBe('Shell');
});

test('the connection types stand in the order of the design, the rest as the server sends them', () => {
	const order = (...names: string[]) => tileGroups(names.map((n) => type(n)))[0].tiles.map((t) => t.value);
	expect(order('mcp', 'site')).toEqual(['site', 'mcp']);
	expect(order('elasticsearch', 'mongodb', 'mysql', 'postgres', 'redis')).toEqual(['postgres', 'mysql', 'mongodb', 'redis', 'elasticsearch']);
	expect(order('azure_portal', 'gcp_console')).toEqual(['gcp_console', 'azure_portal']);
	expect(order('ssh', 'tcp', 'telnet', 'udp')).toEqual(['ssh', 'tcp', 'telnet', 'udp']);
});

test('a resource shows the icon of the preset it was made from, else that of its type', () => {
	const site = { type: 'site', presetId: '', configJson: '{"preset":"grafana"}' };
	expect(resourceIcon(site)).toBe('brands/grafana');
	expect(resourceIcon({ ...site, configJson: '{}' })).toBe(typeIcon('site'));
	const own = { type: 'tcp', presetId: orgPreset.presetId, configJson: '{}' };
	expect(resourceIcon(own, [{ ...orgPreset, icon: 'storage' } as ResourceType])).toBe('storage');
	// without the list of types an organization's preset is not known
	expect(resourceIcon(own)).toBe(typeIcon('tcp'));
});

test('presetOf finds the built-in preset of a site config, else the organization preset', () => {
	const types = [builtin('grafana'), orgPreset];
	expect(presetOf(types, { type: 'site', presetId: '', configJson: '{"preset":"grafana"}' })?.presetId).toBe('builtin:grafana');
	expect(presetOf(types, { type: 'tcp', presetId: orgPreset.presetId, configJson: '{"preset":"grafana"}' })).toBe(orgPreset);
	expect(presetOf(types, { type: 'site', presetId: '', configJson: 'nope' })).toBeUndefined();
});

test('a script hint splits into the command and the script; another hint stays whole', () => {
	expect(splitHint('werbot connect --exec ./do.sh <resource>  # do.sh: doctl --api-url "$WERBOT_SITE_URL" list')).toEqual({
		command: 'werbot connect --exec ./do.sh <resource>',
		file: 'do.sh',
		script: 'doctl --api-url "$WERBOT_SITE_URL" list'
	});
	expect(splitHint('psql -h {host}')).toEqual({ command: 'psql -h {host}', file: '', script: '' });
});

test('otherAddress names the preset address only when the upstream points elsewhere', () => {
	const fixed = 'https://api.hetzner.cloud';
	expect(otherAddress('https://api.hetzner.cloud/v1', fixed)).toBe('');
	expect(otherAddress('https://api.hetzner.cloud:443', fixed)).toBe('');
	expect(otherAddress('https://api.hetzner.com', fixed)).toBe(fixed);
	expect(otherAddress('http://api.hetzner.cloud', fixed)).toBe(fixed);
	expect(otherAddress('https://', fixed)).toBe('');
	expect(otherAddress('https://api.hetzner.com', '')).toBe('');
});

test('the credential form starts with the kind of the preset when the type takes it', () => {
	const kinds = ['api_key', 'basic', 'headers'];
	expect(preferredKind(kinds, builtin('prometheus', { credentialKind: 'basic' }))).toBe('basic');
	expect(preferredKind(kinds, builtin('grafana', { credentialKind: 'none' }))).toBe('api_key');
	expect(preferredKind(kinds, undefined)).toBe('api_key');
	expect(headersPlaceholder(['X-API-KEY'])).toBe('{"X-API-KEY":"…"}');
	expect(headersPlaceholder([])).toBe('{"X-Api-Key": "…"}');
});

// PresetInfo carries neither the approval classes, nor whether any role is free text,
// nor the default role: the web states them, the catalogue has the last word
test('what the web states about presets matches the catalogue', () => {
	const dir = new URL('../../../../internal/connector/site/presets/', import.meta.url);
	const catalog = readdirSync(dir)
		.filter((f) => f.endsWith('.json'))
		.map((f) => JSON.parse(readFileSync(new URL(f, dir), 'utf8')));
	expect(catalog.length).toBe(21);
	const byName = <T>(list: [string, T][]) => Object.fromEntries(list);
	expect(approvalClasses).toEqual(byName(catalog.filter((p) => p.approval?.length).map((p) => [p.name, p.approval])));
	expect([...anyRole].sort()).toEqual(catalog.filter((p) => p.role_map && !p.role_map.roles?.length).map((p) => p.name).sort());
	for (const p of catalog) {
		// the form shows the first role as the default one
		if (p.role_map?.default) expect(p.role_map.roles[0]).toBe(p.role_map.default);
		if (p.launch_hint?.includes('#')) expect(splitHint(p.launch_hint).script).not.toBe('');
		const icon = resourceTypeIcon(builtin(p.name));
		expect(resolveIcon(icon), p.name).toBeDefined();
		// the licences of these two logos want their text shipped: they have icons of the set
		const plain: Record<string, string> = { jenkins: 'workflow_journey', netbox: 'hub' };
		expect(icon, p.name).toEqual(plain[p.name] ?? expect.stringMatching(/^brands\//));
	}
	// one logo a product: the three presets of Grafana share theirs, as do the two of Portainer and of Rancher
	expect(new Set(catalog.map((p) => resourceTypeIcon(builtin(p.name)))).size).toBe(17);
});
