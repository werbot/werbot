import { create } from '@bufbuild/protobuf';
import { anyPack } from '@bufbuild/protobuf/wkt';
import { helmCommand } from '#lib/gateways/install.js';
import { ConfigSchema } from '#lib/gen/werbot/connector/kubernetes/v1/kubernetes_pb.js';
import { m } from '#lib/paraglide/messages.js';
import type { ConfigValue } from './forms/index';
import KubernetesConfigForm from './forms/KubernetesConfigForm.svelte';

export const kubeForms = { kubernetes: KubernetesConfigForm };

export type GroupMap = { teamId: string; groups: string[] }[];

export type KubeFields = {
	mode: string;
	server: string;
	caPem: string;
	slug: string;
	/** teamId "*" is everyone */
	groupMap: GroupMap;
	allowSystemGroups: boolean;
};

// the limits of the server (internal/connector/kubernetes), which stays the authority
const MAX_MAPPINGS = 64;
const MAX_GROUPS = 32;
const MAX_GROUP_NAME = 253;
const printable = /^[\p{L}\p{M}\p{N}\p{P}\p{S} ]+$/u;
const label = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;
const bytes = (s: string) => new TextEncoder().encode(s).length;
const isSystem = (group: string) => group.startsWith('system:');

/** One group name per line: a comma is part of a name. */
export const groupNames = (text: string): string[] =>
	text
		.split('\n')
		.map((s) => s.trim())
		.filter(Boolean);

/** Every name of the mappings once, sorted. */
const groupsOf = (groupMap: { groups: string[] }[]): string[] => [...new Set(groupMap.flatMap((g) => g.groups))].sort();

export const systemGroups = (groupMap: { groups: string[] }[]): string[] => groupsOf(groupMap).filter(isSystem);

const printableName = (g: string) => g === g.trim() && printable.test(g);

// The field checks below return why the server would refuse the value, for the field to show; undefined: it takes it.

/** Why the groups of one mapping are refused. */
export function groupsError(names: string[]): string | undefined {
	if (!names.length) return m.resources_kube_groups_missing();
	if (names.length > MAX_GROUPS) return m.resources_kube_groups_too_many();
	if (names.some((g) => [...g].length > MAX_GROUP_NAME)) return m.resources_kube_groups_too_long();
	if (!names.every(printableName)) return m.resources_kube_groups_unprintable();
}

/** Empty is the resource name. */
export function slugError(slug: string): string | undefined {
	const s = slug.trim();
	if (s && !label.test(s)) return m.resources_kube_slug_invalid();
}

// an https URL with a host and no userinfo, query or fragment
function isApiServer(s: string): boolean {
	if (!/^https:\/\/[^/]/i.test(s) || /[\s?#]/.test(s) || bytes(s) > 2048 || !URL.canParse(s)) return false;
	const u = new URL(s);
	return !u.username && !u.password && u.port !== '0';
}

export function serverError(server: string): string | undefined {
	if (!isApiServer(server.trim())) return m.resources_kube_server_invalid();
}

export function caError(caPem: string): string | undefined {
	if (bytes(caPem) > 16384) return m.resources_kube_ca_too_large();
}

const validMapping = ({ teamId, groups }: GroupMap[number]) => !!teamId && !groupsError(groups);

// a row with nothing chosen is dropped
function mappings(groupMap: GroupMap, allowSystemGroups: boolean): GroupMap {
	const rows = groupMap.filter((r) => r.teamId || r.groups.length);
	if (rows.length > MAX_MAPPINGS || !rows.every(validMapping)) throw new Error('invalid group mapping');
	if (!allowSystemGroups && systemGroups(rows).length) throw new Error('system groups are not allowed');
	return rows;
}

/** The names the gateway must be able to impersonate; undefined while the server would refuse a mapping. */
export function impersonatedGroups(groupMap: GroupMap, allowSystemGroups: boolean): string[] | undefined {
	try {
		return groupsOf(mappings(groupMap, allowSystemGroups));
	} catch {
		return undefined;
	}
}

/** Throws when the server would refuse the values; the form treats that as an invalid value. */
export function kubeConfigValue(v: KubeFields): ConfigValue {
	const { mode, allowSystemGroups } = v;
	const external = mode === 'kubeconfig';
	if (!external && mode !== 'in_cluster') throw new Error('unknown mode');
	// in_cluster takes the address and the CA from the pod
	const [server, caPem] = external ? [v.server.trim(), v.caPem] : ['', ''];
	// outside kubeconfig mode there is no server and no CA to refuse
	const refused = (external ? (serverError(server) ?? caError(caPem)) : undefined) ?? slugError(v.slug);
	if (refused) throw new Error(refused);
	const slug = v.slug.trim();
	const groupMap = mappings(v.groupMap, allowSystemGroups);
	return { config: anyPack(ConfigSchema, create(ConfigSchema, { mode, server, caPem, slug, groupMap, allowSystemGroups })) };
}

// one POSIX shell word, whatever the text
const shellWord = (s: string) => `'${s.replaceAll("'", `'\\''`)}'`;

/** helmCommand plus what kubernetes resources with mode in_cluster need of the chart. The groups go as JSON:
 * helm reads no list syntax inside them. */
export function inClusterHelm(webURL: string, token: string, version: string, edition?: string, groups: readonly string[] = []): string | undefined {
	const command = helmCommand(webURL, token, version, edition);
	if (!command) return undefined;
	const list = groups.length ? ` --set-json ${shellWord(`kubernetes.groups=${JSON.stringify(groups)}`)}` : '';
	return `${command} --set kubernetes.inCluster=true --set https.enabled=true --set service.enabled=true${list}`;
}

// the warnings of the resource check (internal/gateway/kubeproxy/check.go); the server may send newer ones
const warnings: Record<string, () => string> = {
	'excess:*': m.resources_kube_warning_excess_all,
	'excess:bind': m.resources_kube_warning_excess_bind,
	'excess:escalate': m.resources_kube_warning_excess_escalate,
	'excess:nodes/proxy': m.resources_kube_warning_excess_nodes_proxy,
	legacy_token: m.resources_kube_warning_legacy_token,
	legacy_impersonation: m.resources_kube_warning_legacy_impersonation,
	users_unconfirmed: m.resources_kube_warning_users_unconfirmed,
	requests_unconfirmed: m.resources_kube_warning_requests_unconfirmed
};

/** What to do about a warning; an unknown code is its own text. */
export const warningLabel = (code: string): string => (Object.hasOwn(warnings, code) ? warnings[code]() : code);

/** A role limited by name or to namespaces leaves the unconfirmed rights on purpose: a hint, not a fault. */
export const warningTone = (code: string) => (code === 'users_unconfirmed' || code === 'requests_unconfirmed' ? 'info' : 'warning');
