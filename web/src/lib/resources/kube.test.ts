import { execFileSync } from 'node:child_process';
import { anyUnpack } from '@bufbuild/protobuf/wkt';
import { expect, test } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { ConfigSchema } from '#lib/gen/werbot/connector/kubernetes/v1/kubernetes_pb.js';
import { helmCommand } from '#lib/gateways/install.js';
import { configFormFor } from './forms/index';
import KubernetesConfigForm from './forms/KubernetesConfigForm.svelte';
import { caError, groupNames, groupsError, impersonatedGroups, inClusterHelm, kubeConfigValue, serverError, slugError, systemGroups, warningLabel, warningTone, type KubeFields } from './kube';

const TEAM = '0a1b2c3d-0000-4000-8000-000000000001';
const base: KubeFields = { mode: 'kubeconfig', server: ' https://k8s.example.test:6443 ', caPem: '', slug: ' prod ', groupMap: [], allowSystemGroups: false };
const config = (v: Partial<KubeFields>) => anyUnpack(kubeConfigValue({ ...base, ...v }).config!, ConfigSchema)!;
const one = (...groups: string[]) => ({ groupMap: [{ teamId: '*', groups }] });

test('kubernetes has its own form', () => {
	expect(configFormFor('kubernetes')).toBe(KubernetesConfigForm);
});

test('kubeConfigValue packs mode, server, slug and group mappings', () => {
	const c = config({ groupMap: [{ teamId: TEAM, groups: ['devs', 'ops'] }, { teamId: '*', groups: ['viewers'] }, { teamId: '', groups: [] }] });
	expect([c.mode, c.server, c.slug]).toEqual(['kubeconfig', 'https://k8s.example.test:6443', 'prod']);
	expect(c.groupMap.map((g) => [g.teamId, g.groups])).toEqual([[TEAM, ['devs', 'ops']], ['*', ['viewers']]]);
});

test('in_cluster sends no server and no CA', () => {
	const c = config({ mode: 'in_cluster', server: 'https://left.example.test', caPem: 'PEM' });
	expect([c.mode, c.server, c.caPem]).toEqual(['in_cluster', '', '']);
});

test('kubeConfigValue refuses what the server refuses', () => {
	const bad: Partial<KubeFields>[] = [
		{ mode: 'eks' },
		{ server: '' },
		{ server: 'http://k8s.example.test' },
		{ server: 'https:k8s.example.test' },
		{ server: 'https://user@k8s.example.test' },
		{ server: 'https://k8s.example.test/?a=1' },
		{ server: 'https://k8s.example.test/#a' },
		{ server: 'https://k8s.example.test:0' },
		{ server: `https://k8s.example.test/${'a'.repeat(2048)}` },
		{ caPem: 'a'.repeat(16385) },
		{ slug: 'Not_A_Label' },
		{ slug: 'a.b' },
		{ groupMap: Array.from({ length: 65 }, () => ({ teamId: '*', groups: ['devs'] })) },
		{ groupMap: [{ teamId: '', groups: ['devs'] }] },
		{ groupMap: [{ teamId: '*', groups: [] }] },
		one(...Array.from({ length: 33 }, (_, i) => `g${i}`)),
		one('a'.repeat(254)),
		one(''),
		one(' devs'),
		one('devs '),
		one('de\tvs'),
		one('de\u00a0vs'),
		one('system:test-group')
	];
	for (const v of bad) expect(() => config(v), JSON.stringify(v).slice(0, 80)).toThrow();
});

test('kubeConfigValue takes the limits themselves', () => {
	expect(config({ groupMap: Array.from({ length: 64 }, () => ({ teamId: '*', groups: ['devs'] })) }).groupMap).toHaveLength(64);
	expect(config(one(...Array.from({ length: 32 }, (_, i) => `g${i}`))).groupMap[0].groups).toHaveLength(32);
	// characters, not UTF-16 units
	expect(config(one('\u{1d400}'.repeat(253), 'cn=a, dc=b')).groupMap[0].groups).toHaveLength(2);
});

test('a system: group needs the switch', () => {
	const c = config({ ...one('system:test-group'), allowSystemGroups: true });
	expect([c.allowSystemGroups, c.groupMap[0].groups]).toEqual([true, ['system:test-group']]);
});

test('groupNames takes one name per line, commas stay', () => {
	expect(groupNames(' devs \r\n\ncn=a,dc=b\n')).toEqual(['devs', 'cn=a,dc=b']);
});

test('systemGroups lists the system: names once, sorted', () => {
	expect(systemGroups([{ groups: ['devs', 'system:test-group'] }, { groups: ['system:a', 'system:test-group'] }])).toEqual(['system:a', 'system:test-group']);
});

const FLAGS = ' --set kubernetes.inCluster=true --set https.enabled=true --set service.enabled=true';
const web = 'https://w.example.test';

test('inClusterHelm is helmCommand with the cluster values', () => {
	expect(inClusterHelm(web, 'wjt_a.b', '1.5.0')).toBe(helmCommand(web, 'wjt_a.b', '1.5.0') + FLAGS);
});

test('inClusterHelm is undefined where helmCommand is', () => {
	expect(inClusterHelm(web, 'wjt_a.b', 'dev', 'enterprise', ['devs'])).toBeUndefined();
});

test('a group name breaks neither the shell command nor the helm value', () => {
	const groups = [`o'brien`, 'a b', 'cn=a,dc=b', '{x}', '$(exit 1)', '`id`', 'a"b\\c', ';&|><*!'];
	const command = inClusterHelm(web, 'wjt_a.b', '1.5.0', 'community', groups)!;
	const prefix = `${helmCommand(web, 'wjt_a.b', '1.5.0')}${FLAGS} --set-json `;
	expect(command.startsWith(prefix)).toBe(true);
	// a real shell reads the argument back as one word
	const word = execFileSync('sh', ['-c', `printf '%s\\000' ${command.slice(prefix.length)}`], { encoding: 'utf8' });
	const words = word.split('\0').slice(0, -1);
	expect(words).toHaveLength(1);
	expect(words[0].startsWith('kubernetes.groups=')).toBe(true);
	expect(JSON.parse(words[0].slice('kubernetes.groups='.length))).toEqual(groups);
});

test('slugError: empty is the resource name, else one DNS label', () => {
	for (const ok of ['', '  ', 'prod', ' prod-1 ']) expect(slugError(ok), ok).toBeUndefined();
	for (const bad of ['Prod', 'a.b', '-a', 'a'.repeat(64)]) expect(slugError(bad), bad).toBe(m.resources_kube_slug_invalid());
});

test('serverError: a plain https URL with a host', () => {
	expect(serverError(' https://k8s.example.test:6443 ')).toBeUndefined();
	for (const bad of ['', 'http://k8s.example.test', 'https://k8s.example.test?a=1', 'https://[bad']) expect(serverError(bad), bad).toBe(m.resources_kube_server_invalid());
});

test('groupsError: a mapping needs a group', () => {
	expect(groupsError(['devs'])).toBeUndefined();
	expect(groupsError([])).toBe(m.resources_kube_groups_missing());
});

test('groupsError: at most 32 groups', () => {
	const names = (n: number) => Array.from({ length: n }, (_, i) => `g${i}`);
	expect(groupsError(names(32))).toBeUndefined();
	expect(groupsError(names(33))).toBe(m.resources_kube_groups_too_many());
});

test('groupsError: at most 253 characters each', () => {
	expect(groupsError(['a'.repeat(253)])).toBeUndefined();
	expect(groupsError(['devs', 'a'.repeat(254)])).toBe(m.resources_kube_groups_too_long());
});

test('groupsError: printable characters without a space at an end', () => {
	for (const bad of ['de\tvs', 'de\u00a0vs', 'devs ']) expect(groupsError([bad]), JSON.stringify(bad)).toBe(m.resources_kube_groups_unprintable());
});

test('impersonatedGroups lists every name once, sorted', () => {
	const map = [{ teamId: '*', groups: ['ops', 'devs'] }, { teamId: TEAM, groups: ['devs', 'admins'] }, { teamId: '', groups: [] }];
	expect(impersonatedGroups(map, false)).toEqual(['admins', 'devs', 'ops']);
	expect(impersonatedGroups([], false)).toEqual([]);
});

test('impersonatedGroups is undefined while a mapping is invalid', () => {
	expect(impersonatedGroups([{ teamId: '', groups: ['devs'] }], false)).toBeUndefined();
	expect(impersonatedGroups(one('a'.repeat(254)).groupMap, false)).toBeUndefined();
});

test('impersonatedGroups names a system: group only with the switch', () => {
	const map = one('system:test-group').groupMap;
	expect(impersonatedGroups(map, false)).toBeUndefined();
	expect(impersonatedGroups(map, true)).toEqual(['system:test-group']);
});

test('caError: at most 16384 bytes', () => {
	expect(caError('')).toBeUndefined();
	// bytes, not characters
	expect(caError('\u00e9'.repeat(8192))).toBeUndefined();
	expect(caError('\u00e9'.repeat(8192) + 'a')).toBe(m.resources_kube_ca_too_large());
});

// the codes of internal/gateway/kubeproxy/check.go
const FAULTS = ['excess:*', 'excess:bind', 'excess:escalate', 'excess:nodes/proxy', 'legacy_token', 'legacy_impersonation'];
const HINTS = ['users_unconfirmed', 'requests_unconfirmed'];

test('warningLabel: every code of the check has its own sentence', () => {
	const labels = [...FAULTS, ...HINTS].map(warningLabel);
	for (const [i, code] of [...FAULTS, ...HINTS].entries()) expect(labels[i], code).not.toBe(code);
	expect(new Set(labels).size).toBe(labels.length);
	expect(warningLabel('users_unconfirmed')).toContain('werbot:<login>');
});

test('warningLabel shows an unknown code as it is', () => {
	for (const code of ['new_code', 'constructor', '<b>x</b>']) expect(warningLabel(code)).toBe(code);
});

test('warningTone: the two unconfirmed rights are hints, everything else is a warning', () => {
	expect(HINTS.map(warningTone)).toEqual(['info', 'info']);
	expect([...FAULTS, 'new_code'].map(warningTone)).toEqual(Array(FAULTS.length + 1).fill('warning'));
});
