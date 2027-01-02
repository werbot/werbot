import type { Component, Snippet } from 'svelte';
import { create } from '@bufbuild/protobuf';
import { anyPack, DurationSchema, type Any } from '@bufbuild/protobuf/wkt';
import { ConfigSchema } from '#lib/gen/werbot/connector/ssh/v1/ssh_pb.js';
import { ConfigSchema as TelnetConfigSchema } from '#lib/gen/werbot/connector/telnet/v1/telnet_pb.js';
import { ConfigSchema as TcpConfigSchema } from '#lib/gen/werbot/connector/tcp/v1/tcp_pb.js';
import { ConfigSchema as UdpConfigSchema } from '#lib/gen/werbot/connector/udp/v1/udp_pb.js';
import { ConfigSchema as PostgresConfigSchema } from '#lib/gen/werbot/connector/postgres/v1/postgres_pb.js';
import { ConfigSchema as MysqlConfigSchema } from '#lib/gen/werbot/connector/mysql/v1/mysql_pb.js';
import { ConfigSchema as RedisConfigSchema } from '#lib/gen/werbot/connector/redis/v1/redis_pb.js';
import { ConfigSchema as MongodbConfigSchema } from '#lib/gen/werbot/connector/mongodb/v1/mongodb_pb.js';
import { ConfigSchema as ElasticsearchConfigSchema } from '#lib/gen/werbot/connector/elasticsearch/v1/elasticsearch_pb.js';
import { ConfigSchema as McpConfigSchema, type ToolClassRule } from '#lib/gen/werbot/connector/mcp/v1/mcp_pb.js';
import { ConfigSchema as SiteConfigSchema } from '#lib/gen/werbot/connector/site/v1/site_pb.js';
import type { Resource, ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
import SshConfigForm from './SshConfigForm.svelte';
import TelnetConfigForm from './TelnetConfigForm.svelte';
import TcpConfigForm from './TcpConfigForm.svelte';
import UdpConfigForm from './UdpConfigForm.svelte';
import PostgresConfigForm from './PostgresConfigForm.svelte';
import MysqlConfigForm from './MysqlConfigForm.svelte';
import RedisConfigForm from './RedisConfigForm.svelte';
import MongoConfigForm from './MongoConfigForm.svelte';
import ElasticsearchConfigForm from './ElasticsearchConfigForm.svelte';
import McpConfigForm from './McpConfigForm.svelte';
import SiteConfigForm from './SiteConfigForm.svelte';
import JsonConfigForm from './JsonConfigForm.svelte';
import { consoleForms } from './consoles';
import { kubeForms } from '../kube';
import { parsePorts } from './ports';
import { splitList } from '#lib/resources/agentCredential.js';
import { CLASSES } from '#lib/policies/classes.js';

export type ConfigValue = { config?: Any; configJson?: string };
export type ConfigFormProps = {
	type: ResourceType;
	types: ResourceType[];
	initial?: Resource;
	gatewayId?: string;
	onchange: (v: ConfigValue) => void;
	/** hands over the fields that few people need: a new resource shows them folded */
	onrare: (fields: Snippet) => void;
};

export const configForms: Record<string, Component<ConfigFormProps>> = {
	ssh: SshConfigForm,
	telnet: TelnetConfigForm,
	tcp: TcpConfigForm,
	udp: UdpConfigForm,
	postgres: PostgresConfigForm,
	mysql: MysqlConfigForm,
	redis: RedisConfigForm,
	mongodb: MongoConfigForm,
	elasticsearch: ElasticsearchConfigForm,
	mcp: McpConfigForm,
	site: SiteConfigForm,
	...consoleForms,
	...kubeForms
};

export function configFormFor(type: string): Component<ConfigFormProps> {
	return configForms[type] ?? JsonConfigForm;
}

export function sshConfigValue(v: {
	host: string;
	port: number;
	login: string;
	portForwarding: boolean;
	remoteForwarding: boolean;
	hostCertRequired?: boolean;
	agentLogin?: string;
}): ConfigValue {
	return { config: anyPack(ConfigSchema, create(ConfigSchema, v)) };
}

export function telnetConfigValue(v: { host: string; port: number; login: string }): ConfigValue {
	return { config: anyPack(TelnetConfigSchema, create(TelnetConfigSchema, v)) };
}

// Port texts are parsed here and throw when the server would refuse them; the forms treat that as an invalid value.
function requiredPorts(text: string) {
	const ports = parsePorts(text);
	if (!ports.length) throw new Error('ports required');
	return ports;
}

export function tcpConfigValue(v: { host: string; ports: string }): ConfigValue {
	return { config: anyPack(TcpConfigSchema, create(TcpConfigSchema, { host: v.host, ports: requiredPorts(v.ports) })) };
}

// flowIdle is whole seconds, empty for the gateway default; anything else throws.
export function udpConfigValue(v: { host: string; ports: string; flowIdle: string }): ConfigValue {
	if (v.flowIdle && !/^\d+$/.test(v.flowIdle)) throw new Error('flow idle must be whole seconds');
	const flowIdle = v.flowIdle ? create(DurationSchema, { seconds: BigInt(v.flowIdle) }) : undefined;
	return { config: anyPack(UdpConfigSchema, create(UdpConfigSchema, { host: v.host, ports: requiredPorts(v.ports), flowIdle })) };
}

export const sslmodes = ['verify-full', 'verify-ca', 'disable'];

export type PostgresFields = {
	host: string;
	port: string;
	database: string;
	/** comma separated path.Match globs; empty allows any database */
	allowedDatabases: string;
	sslmode: string;
	caPem: string;
	recordParams: boolean;
	username: string;
	/** comma separated table globs whose reads are class secrets */
	secretTables: string;
	agentUsername: string;
};

// Throws when the server would refuse the port, the TLS mode or a verify-ca without ca_pem; the forms treat that as an invalid value.
function checkDb(v: { port: string; caPem: string }, mode: string) {
	const port = v.port ? Number(v.port) : 0;
	if (!Number.isInteger(port) || port < 0 || port > 65535) throw new Error('port out of range');
	if (!sslmodes.includes(mode)) throw new Error('unknown tls mode');
	if (mode === 'verify-ca' && !v.caPem.trim()) throw new Error('verify-ca needs ca_pem');
	return port;
}

export function postgresConfigValue(v: PostgresFields): ConfigValue {
	const port = checkDb(v, v.sslmode);
	const [allowedDatabases, secretTables] = [splitList(v.allowedDatabases), splitList(v.secretTables)];
	const { host, database, sslmode, caPem, recordParams, username, agentUsername } = v;
	return {
		config: anyPack(
			PostgresConfigSchema,
			create(PostgresConfigSchema, { host, port, database, allowedDatabases, sslmode, caPem, recordParams, username, secretTables, agentUsername })
		)
	};
}

export type MysqlFields = Omit<PostgresFields, 'sslmode'> & { tlsMode: string };

// An empty port stays 0, the server default 3306; tls_mode shares the sslmodes values.
export function mysqlConfigValue(v: MysqlFields): ConfigValue {
	const port = checkDb(v, v.tlsMode);
	const [allowedDatabases, secretTables] = [splitList(v.allowedDatabases), splitList(v.secretTables)];
	const { host, database, tlsMode, caPem, recordParams, username, agentUsername } = v;
	return { config: anyPack(MysqlConfigSchema, create(MysqlConfigSchema, { host, port, database, allowedDatabases, tlsMode, caPem, recordParams, username, secretTables, agentUsername })) };
}

export type RedisFields = {
	host: string;
	port: string;
	tlsMode: string;
	caPem: string;
	username: string;
	agentUsername: string;
	recordValues: boolean;
};

// Throws on an empty host; an empty port stays 0, the server default 6379.
export function redisConfigValue(v: RedisFields): ConfigValue {
	if (!v.host.trim()) throw new Error('host required');
	const port = checkDb(v, v.tlsMode);
	const { host, tlsMode, caPem, username, agentUsername, recordValues } = v;
	return { config: anyPack(RedisConfigSchema, create(RedisConfigSchema, { host, port, tlsMode, caPem, username, agentUsername, recordValues })) };
}

export type MongoFields = {
	host: string;
	port: string;
	replicaSet: string;
	tlsMode: string;
	caPem: string;
	authDb: string;
	/** comma separated path.Match globs; empty allows every database, admin included */
	allowedDatabases: string;
	/** comma separated db.collection globs whose reads are class secrets */
	secretTables: string;
	username: string;
	agentUsername: string;
};

/** Whether every secret table glob of a MongoDB resource is "db.collection". */
export const secretCollectionsValid = (text: string) => splitList(text).every((t) => t.includes('.'));

// Throws on an empty host or a secret table glob without the "db.collection" dot; an empty port stays 0, the server default 27017.
export function mongoConfigValue(v: MongoFields): ConfigValue {
	if (!v.host.trim()) throw new Error('host required');
	const port = checkDb(v, v.tlsMode);
	const [allowedDatabases, secretTables] = [splitList(v.allowedDatabases), splitList(v.secretTables)];
	if (!secretCollectionsValid(v.secretTables)) throw new Error('secret tables are db.collection');
	const { host, replicaSet, tlsMode, caPem, authDb, username, agentUsername } = v;
	return { config: anyPack(MongodbConfigSchema, create(MongodbConfigSchema, { host, port, replicaSet, tlsMode, caPem, authDb, allowedDatabases, secretTables, username, agentUsername })) };
}

export type ElasticsearchFields = { url: string; caPem: string; secretTables: string; username: string; agentUsername: string };

// Throws unless the url is what the server's ParseURL takes: http(s), a host, a port above 0, no userinfo, query or fragment, no spaces, a path of "" or "/" as written.
export function elasticsearchConfigValue(v: ElasticsearchFields): ConfigValue {
	const u = new URL(v.url);
	const path = v.url.replace(/^https?:\/\/[^/?#]*/i, '');
	if (v.url !== v.url.trim() || !/^https?:$/.test(u.protocol) || u.username || u.password || u.port === '0' || u.search || u.hash || (path !== '' && path !== '/')) throw new Error('invalid url');
	const secretTables = splitList(v.secretTables);
	const { url, caPem, username, agentUsername } = v;
	return { config: anyPack(ElasticsearchConfigSchema, create(ElasticsearchConfigSchema, { url, caPem, secretTables, username, agentUsername })) };
}

export const mcpAuthModes = ['none', 'headers', 'oauth', 'assertion'];

export type McpFields = {
	url: string;
	authMode: string;
	oauthClientId: string;
	/** comma separated */
	oauthScopes: string;
	/** one rule per line: "<glob>: <class>, <class>" */
	toolClasses: string;
	trustAnnotations: boolean;
	assertionAudience: string;
	caPem: string;
};

/** The text of tool_classes rules, one "<glob>: <classes>" line each. */
export const toolClassesText = (rules: ToolClassRule[]): string => rules.map((r) => `${r.pattern}: ${r.classes.join(', ')}`).join('\n');

// Throws on a line without a glob or with a class the server does not know.
export function parseToolClasses(text: string) {
	return text
		.split('\n')
		.filter((l) => l.trim())
		.map((line) => {
			const i = line.lastIndexOf(':');
			const [pattern, classes] = [line.slice(0, i).trim(), splitList(line.slice(i + 1))];
			if (i < 0 || !pattern || !classes.length || classes.some((c) => !(CLASSES as readonly string[]).includes(c))) throw new Error('invalid tool class rule');
			return { pattern, classes };
		});
}

// Throws on a url that is not https; the oauth and assertion fields are sent only in their mode, as the server requires.
export function mcpConfigValue(v: McpFields): ConfigValue {
	if (new URL(v.url).protocol !== 'https:' || !mcpAuthModes.includes(v.authMode)) throw new Error('invalid url or auth mode');
	const oauth = v.authMode === 'oauth';
	return {
		config: anyPack(
			McpConfigSchema,
			create(McpConfigSchema, {
				url: v.url,
				authMode: v.authMode,
				oauthClientId: oauth ? v.oauthClientId.trim() : '',
				oauthScopes: oauth ? splitList(v.oauthScopes) : [],
				toolClasses: parseToolClasses(v.toolClasses),
				trustAnnotations: v.trustAnnotations,
				assertionAudience: v.authMode === 'assertion' ? v.assertionAudience.trim() : '',
				caPem: v.caPem
			})
		)
	};
}

/** The port werbot connect listens on for a stored (valid) mcp url: its port (443 without one), +10000 below 1024 (connectcli.DefaultLocalPort). */
export function mcpLocalPort(url: string): number {
	const port = Number(new URL(url).port) || 443;
	return port < 1024 ? port + 10000 : port;
}

export type SiteFields = {
	upstream: string;
	caPem: string;
	tlsSkipVerify: boolean;
	slug: string;
	jwt: boolean;
	/** comma separated: email, groups */
	jwtClaims: string;
	passAuthorization: boolean;
	logBodies: boolean;
	allowWebsocket: boolean;
	/** built-in application preset, then its settings */
	preset?: string;
	/** the preset signs users in with an identity header */
	headerSso?: boolean;
	headerSsoAck?: boolean;
	headerSsoAllowlist?: boolean;
	roleRules?: { teamId: string; role: string }[];
};

/** What a new site resource starts with besides empty fields. */
export const siteDefaults = { allowWebsocket: true };

// a row with nothing chosen is dropped; the server refuses half of a rule
function roleRulesOf(rows: NonNullable<SiteFields['roleRules']>) {
	const rules = rows.filter((r) => r.teamId || r.role);
	if (rules.some((r) => !r.teamId || !r.role)) throw new Error('a role rule needs a team and a role');
	return rules;
}

// Throws on an upstream that is not https, http or h2c with a host, and on header SSO without its acknowledgement;
// jwt_claims are sent only with jwt, as the server requires.
export function siteConfigValue(v: SiteFields): ConfigValue {
	const u = new URL(v.upstream);
	if (!['https:', 'http:', 'h2c:'].includes(u.protocol) || !u.hostname) throw new Error('invalid upstream');
	if (v.headerSso && !v.headerSsoAck) throw new Error('header SSO needs an acknowledgement');
	const { upstream, caPem, tlsSkipVerify, slug, jwt, passAuthorization, logBodies, allowWebsocket, preset, headerSsoAck, headerSsoAllowlist } = v;
	const jwtClaims = jwt ? splitList(v.jwtClaims) : [];
	const roleRules = roleRulesOf(v.roleRules ?? []);
	const fields = { upstream, caPem, tlsSkipVerify, slug: slug.trim(), jwt, jwtClaims, passAuthorization, logBodies, allowWebsocket, preset, headerSsoAck, headerSsoAllowlist, roleRules };
	return { config: anyPack(SiteConfigSchema, create(SiteConfigSchema, fields)) };
}
