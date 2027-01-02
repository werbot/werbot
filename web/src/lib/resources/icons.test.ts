import { readdirSync } from 'node:fs';
import { expect, test } from 'vitest';
import { iconNames, resolveIcon } from '#lib/ui/icons.js';
import type { ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
import { categoryIcon, categoryLabel, groupTypes, resourceTypeIcon, typeIcon, typeLabel } from './icons.js';

const t = (name: string, category: string) => ({ name, category }) as ResourceType;

test('groupTypes keeps first-seen category order and skips empty categories', () => {
	const groups = groupTypes([t('ssh', 'servers'), t('pg', 'databases'), t('tcp', 'servers')]);
	expect(groups.map((g) => [g.category, g.types.map((x) => x.name)])).toEqual([
		['servers', ['ssh', 'tcp']],
		['databases', ['pg']]
	]);
	expect(groupTypes([])).toEqual([]);
});

test('every mapped icon exists and unknown names fall back', () => {
	for (const c of ['servers', 'databases', 'applications', 'desktops', 'containers', 'clouds']) {
		expect(resolveIcon(categoryIcon(c))).toBeDefined();
	}
	for (const n of ['ssh', 'tcp', 'telnet', 'udp', 'postgres', 'mysql', 'redis', 'mongodb', 'elasticsearch']) expect(resolveIcon(typeIcon(n))).toBeDefined();
	expect(categoryIcon('nope')).toBe('powerplug');
	expect(typeIcon('nope')).toBe('powerplug');
	expect(resolveIcon('powerplug')).toBeDefined();
});

// every directory there is a connector named after its type; console holds what the two cloud consoles share
const serverTypes = readdirSync(new URL('../../../../internal/connector/', import.meta.url), { withFileTypes: true })
	.filter((d) => d.isDirectory() && d.name !== 'console')
	.map((d) => d.name);

test('every type of the server has an icon of its own that exists', () => {
	expect(serverTypes).toContain('ssh');
	for (const n of serverTypes) {
		expect(resolveIcon(typeIcon(n)), n).toBeDefined();
		expect(typeIcon(n), n).not.toBe('powerplug');
	}
	expect(new Set(serverTypes.map(typeIcon)).size).toBe(serverTypes.length);
});

test('every type of the server has a readable name; an unknown one shows its raw name', () => {
	for (const n of serverTypes) expect(typeLabel(n), n).not.toBe(n);
	expect(typeLabel('postgres')).toBe('PostgreSQL');
	expect(typeLabel('mainframe')).toBe('mainframe');
});

test('a logo has one colour: it takes the colour of the text around', () => {
	const logos = iconNames.filter((n) => n.startsWith('brands/'));
	expect(logos.length).toBeGreaterThan(0);
	for (const n of logos) {
		expect(resolveIcon(n)?.colored, n).toBeUndefined();
		expect(resolveIcon(n)?.body, n).not.toMatch(/fill="|stroke="|style=/);
	}
});

test('categoryLabel names known categories and falls back to the raw name', () => {
	expect(categoryLabel('servers')).toBe('Servers');
	expect(categoryLabel('mainframes')).toBe('mainframes');
});

test('the kubernetes icon is its own: no type, category or preset shows it', () => {
	const icon = typeIcon('kubernetes');
	expect(resolveIcon(icon)).toBeDefined();
	const others = [
		...['ssh', 'tcp', 'telnet', 'udp', 'postgres', 'mysql', 'site', 'nope'].map(typeIcon),
		...['servers', 'databases', 'applications', 'desktops', 'containers', 'clouds'].map(categoryIcon),
		...['portainer', 'rancher', 'headlamp', 'netbox', 'hetzner'].map((name) => resourceTypeIcon({ name, baseType: 'site', icon: '', presetId: 'builtin:' + name }))
	];
	expect(others).not.toContain(icon);
});
