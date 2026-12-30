import { anyUnpack } from '@bufbuild/protobuf/wkt';
import { expect, test } from 'vitest';
import { ConfigSchema as SshConfigSchema } from '#lib/gen/werbot/connector/ssh/v1/ssh_pb.js';
import { ConfigSchema as UdpConfigSchema } from '#lib/gen/werbot/connector/udp/v1/udp_pb.js';
import { ConfigSchema as PostgresConfigSchema } from '#lib/gen/werbot/connector/postgres/v1/postgres_pb.js';
import { ConfigSchema as MysqlConfigSchema } from '#lib/gen/werbot/connector/mysql/v1/mysql_pb.js';
import { ConfigSchema as TcpConfigSchema } from '#lib/gen/werbot/connector/tcp/v1/tcp_pb.js';
import { ConfigSchema as RedisConfigSchema } from '#lib/gen/werbot/connector/redis/v1/redis_pb.js';
import { ConfigSchema as MongodbConfigSchema } from '#lib/gen/werbot/connector/mongodb/v1/mongodb_pb.js';
import { ConfigSchema as ElasticsearchConfigSchema } from '#lib/gen/werbot/connector/elasticsearch/v1/elasticsearch_pb.js';
import { ConfigSchema as McpConfigSchema } from '#lib/gen/werbot/connector/mcp/v1/mcp_pb.js';
import { ConfigSchema as SiteConfigSchema } from '#lib/gen/werbot/connector/site/v1/site_pb.js';
import { configForms, configFormFor, mcpConfigValue, mcpLocalPort, toolClassesText, redisConfigValue, mongoConfigValue, elasticsearchConfigValue, sshConfigValue, postgresConfigValue, mysqlConfigValue, tcpConfigValue, telnetConfigValue, udpConfigValue, siteConfigValue, siteDefaults } from './index';
import { parsePorts } from './ports';
import SshConfigForm from './SshConfigForm.svelte';
import MysqlConfigForm from './MysqlConfigForm.svelte';
import SiteConfigForm from './SiteConfigForm.svelte';
import JsonConfigForm from './JsonConfigForm.svelte';

test('ssh, telnet, tcp, udp, postgres, mysql, redis, mongodb, elasticsearch, mcp, site, the two cloud consoles and kubernetes have dedicated forms, unknown types fall back to JSON', () => {
	expect(Object.keys(configForms)).toEqual(['ssh', 'telnet', 'tcp', 'udp', 'postgres', 'mysql', 'redis', 'mongodb', 'elasticsearch', 'mcp', 'site', 'gcp_console', 'azure_portal', 'kubernetes']);
	expect(configFormFor('site')).toBe(SiteConfigForm);
	expect(configFormFor('ssh')).toBe(SshConfigForm);
	expect(configFormFor('mysql')).toBe(MysqlConfigForm);
	expect(configFormFor('echo')).toBe(JsonConfigForm);
});

test('ssh value is packed as Any of werbot.connector.ssh.v1.Config', () => {
	expect(sshConfigValue({ host: 'h', port: 22, login: 'root', portForwarding: true, remoteForwarding: false }).config?.typeUrl).toBe(
		'type.googleapis.com/werbot.connector.ssh.v1.Config'
	);
});

test('ssh value carries remote forwarding', () => {
	const c = anyUnpack(sshConfigValue({ host: 'h', port: 22, login: 'root', portForwarding: false, remoteForwarding: true }).config!, SshConfigSchema);
	expect(c!.remoteForwarding).toBe(true);
	expect(c!.portForwarding).toBe(false);
});

test('ssh value carries the host certificate requirement and the agent login', () => {
	const c = anyUnpack(sshConfigValue({ host: 'h', port: 22, login: 'root', portForwarding: false, remoteForwarding: false, hostCertRequired: true, agentLogin: 'agent' }).config!, SshConfigSchema);
	expect(c!.hostCertRequired).toBe(true);
	expect(c!.agentLogin).toBe('agent');
});

test('telnet value is packed with its type url', () => {
	expect(telnetConfigValue({ host: 'h', port: 23, login: '' }).config?.typeUrl).toBe(
		'type.googleapis.com/werbot.connector.telnet.v1.Config'
	);
});

test('tcp value carries the parsed port ranges', () => {
	const { config } = tcpConfigValue({ host: 'h', ports: '22, 8000-8100' });
	const c = anyUnpack(config!, TcpConfigSchema) as { ports: { port: number; endPort: number }[] };
	expect(c.ports.map((p) => [p.port, p.endPort])).toEqual([[22, 0], [8000, 8100]]);
});

test('udp flow idle is optional', () => {
	expect(udpConfigValue({ host: 'h', ports: '53', flowIdle: '' }).config?.typeUrl).toBe(
		'type.googleapis.com/werbot.connector.udp.v1.Config'
	);
});

test.each(['0', '10-5', '', '70000', '1-70000', 'a', '1-2-3', '10-20, 15', '1,1'])('ports %j are rejected', (text) => {
	expect(() => tcpConfigValue({ host: 'h', ports: text })).toThrow();
});

test('at most 16 ranges', () => {
	const ranges = (n: number) => Array.from({ length: n }, (_, i) => i + 1).join(',');
	expect(parsePorts(ranges(16))).toHaveLength(16);
	expect(() => parsePorts(ranges(17))).toThrow();
});

test('an empty list is valid for binding ports', () => {
	expect(parsePorts('')).toEqual([]);
});

test('udp flow idle is packed in seconds and must be whole', () => {
	const { config } = udpConfigValue({ host: 'h', ports: '53', flowIdle: '30' });
	expect(anyUnpack(config!, UdpConfigSchema)).toMatchObject({ flowIdle: { seconds: 30n } });
	expect(() => udpConfigValue({ host: 'h', ports: '53', flowIdle: '1.5' })).toThrow();
});

test('spaces inside a range are rejected', () => {
	expect(() => parsePorts('22 - 80')).toThrow();
});

const pg = { host: 'db', port: '5432', database: 'app', allowedDatabases: 'app, reports_* ,', sslmode: 'verify-full', caPem: '', recordParams: true, username: 'svc', secretTables: '', agentUsername: '' };

test('postgres value round-trips and splits allowed databases and secret tables', () => {
	const c = anyUnpack(postgresConfigValue({ ...pg, secretTables: ' t ,', agentUsername: 'ro' }).config!, PostgresConfigSchema);
	expect(c).toMatchObject({ host: 'db', port: 5432, database: 'app', allowedDatabases: ['app', 'reports_*'], sslmode: 'verify-full', recordParams: true, username: 'svc', secretTables: ['t'], agentUsername: 'ro' });
});

test('postgres record params false stays explicit', () => {
	expect(anyUnpack(postgresConfigValue({ ...pg, recordParams: false }).config!, PostgresConfigSchema)!.recordParams).toBe(false);
});

test.each([{ port: '70000' }, { port: '1.5' }, { port: '-1' }, { sslmode: 'prefer' }, { sslmode: 'require' }, { sslmode: 'verify-ca' }])('postgres %j is rejected', (o) => {
	expect(() => postgresConfigValue({ ...pg, ...o })).toThrow();
});

test('postgres verify-ca keeps its ca_pem', () => {
	const caPem = '-----BEGIN CERTIFICATE-----';
	expect(anyUnpack(postgresConfigValue({ ...pg, sslmode: 'verify-ca', caPem }).config!, PostgresConfigSchema)).toMatchObject({ sslmode: 'verify-ca', caPem });
});

test('postgres empty port means the default', () => {
	expect(anyUnpack(postgresConfigValue({ ...pg, port: '' }).config!, PostgresConfigSchema)!.port).toBe(0);
});

const my = { host: 'db', port: '', database: 'app', allowedDatabases: 'app, reports_* ,', tlsMode: 'verify-full', caPem: '', recordParams: true, username: 'svc', secretTables: ' app.t ,', agentUsername: 'ro' };

test('mysql value keeps the default port 0, splits lists and packs the tls mode', () => {
	const { config } = mysqlConfigValue(my);
	expect(config?.typeUrl).toBe('type.googleapis.com/werbot.connector.mysql.v1.Config');
	expect(anyUnpack(config!, MysqlConfigSchema)).toMatchObject({
		host: 'db',
		port: 0,
		database: 'app',
		allowedDatabases: ['app', 'reports_*'],
		tlsMode: 'verify-full',
		secretTables: ['app.t'],
		username: 'svc',
		agentUsername: 'ro',
		recordParams: true
	});
});

test('mysql record params false stays explicit and verify-ca keeps its ca_pem', () => {
	expect(anyUnpack(mysqlConfigValue({ ...my, recordParams: false }).config!, MysqlConfigSchema)!.recordParams).toBe(false);
	const caPem = '-----BEGIN CERTIFICATE-----\nx\n-----END CERTIFICATE-----';
	expect(anyUnpack(mysqlConfigValue({ ...my, tlsMode: 'verify-ca', caPem }).config!, MysqlConfigSchema)).toMatchObject({ tlsMode: 'verify-ca', caPem });
});

test.each([{ port: '70000' }, { port: '1.5' }, { tlsMode: 'require' }, { tlsMode: 'prefer' }, { tlsMode: 'verify-ca' }])('mysql %j is rejected', (o) => {
	expect(() => mysqlConfigValue({ ...my, ...o })).toThrow();
});

const rd = { host: 'r', port: '6379', tlsMode: 'disable', caPem: '', username: '', agentUsername: '', recordValues: true };

test('redis value packs the tls mode and record values', () => {
	const { config } = redisConfigValue(rd);
	expect(config?.typeUrl).toBe('type.googleapis.com/werbot.connector.redis.v1.Config');
	expect(anyUnpack(config!, RedisConfigSchema)).toMatchObject({ host: 'r', port: 6379, tlsMode: 'disable', recordValues: true });
	expect(anyUnpack(redisConfigValue({ ...rd, port: '', recordValues: false }).config!, RedisConfigSchema)).toMatchObject({ port: 0, recordValues: false });
});

test.each([{ host: '' }, { host: '  ' }, { port: '70000' }, { tlsMode: 'require' }, { tlsMode: 'verify-ca' }])('redis %j is rejected', (o) => {
	expect(() => redisConfigValue({ ...rd, ...o })).toThrow();
});

const mg = { host: 'm', port: '', replicaSet: '', tlsMode: 'verify-full', caPem: '', authDb: '', allowedDatabases: 'app, reports_* ,', secretTables: ' app.tokens ,', username: 'svc', agentUsername: 'ro' };

test('mongodb value splits lists and keeps the default port 0', () => {
	const { config } = mongoConfigValue(mg);
	expect(config?.typeUrl).toBe('type.googleapis.com/werbot.connector.mongodb.v1.Config');
	expect(anyUnpack(config!, MongodbConfigSchema)).toMatchObject({ host: 'm', port: 0, allowedDatabases: ['app', 'reports_*'], secretTables: ['app.tokens'], username: 'svc', agentUsername: 'ro' });
});

test.each([{ host: '' }, { secretTables: 'users' }, { secretTables: 'a.b, users' }, { tlsMode: 'require' }, { port: '1.5' }])('mongodb %j is rejected', (o) => {
	expect(() => mongoConfigValue({ ...mg, ...o })).toThrow();
});

const es = { url: 'https://es.internal:9200', caPem: '', secretTables: ' audit-* ,', username: '', agentUsername: '' };

test('elasticsearch value packs the url and splits secret tables', () => {
	const { config } = elasticsearchConfigValue(es);
	expect(config?.typeUrl).toBe('type.googleapis.com/werbot.connector.elasticsearch.v1.Config');
	expect(anyUnpack(config!, ElasticsearchConfigSchema)).toMatchObject({ url: 'https://es.internal:9200', secretTables: ['audit-*'] });
	expect(() => elasticsearchConfigValue({ ...es, url: 'http://es' })).not.toThrow();
});

test.each(['', 'ftp://x', 'es', 'https://u:p@es', 'https://es/path', 'https://es/?a=1', 'https://es/#x', 'https://es?', ' https://es', 'https://es ', 'https://es:0', 'https://es/.', 'https://es//', 'https://es/a/..', 'http://'])('elasticsearch url %j is rejected', (url) => {
	expect(() => elasticsearchConfigValue({ ...es, url })).toThrow();
});

const mcp = { url: 'https://mcp.internal/mcp', authMode: 'oauth', oauthClientId: ' werbot ', oauthScopes: 'read, write', toolClasses: 'delete_*: destructive, write\n\nget_*: read', trustAnnotations: true, assertionAudience: 'aud', caPem: '' };

test('mcp value packs the url, the oauth fields of oauth mode and the tool class lines', () => {
	const { config } = mcpConfigValue(mcp);
	expect(config?.typeUrl).toBe('type.googleapis.com/werbot.connector.mcp.v1.Config');
	const c = anyUnpack(config!, McpConfigSchema)!;
	expect(c).toMatchObject({ url: 'https://mcp.internal/mcp', authMode: 'oauth', oauthClientId: 'werbot', oauthScopes: ['read', 'write'], trustAnnotations: true, assertionAudience: '' });
	expect(c.toolClasses.map((r) => [r.pattern, r.classes])).toEqual([['delete_*', ['destructive', 'write']], ['get_*', ['read']]]);
	expect(toolClassesText(c.toolClasses)).toBe('delete_*: destructive, write\nget_*: read');
});

test('mcp value drops the oauth fields outside oauth mode and keeps the audience of assertion mode', () => {
	const c = anyUnpack(mcpConfigValue({ ...mcp, authMode: 'assertion' }).config!, McpConfigSchema)!;
	expect(c).toMatchObject({ oauthClientId: '', oauthScopes: [], assertionAudience: 'aud' });
});

test.each([{ url: 'http://mcp' }, { url: 'mcp' }, { authMode: 'basic' }, { toolClasses: 'get_*' }, { toolClasses: ': read' }, { toolClasses: 'get_*: reading' }, { toolClasses: 'get_*:' }])('mcp %j is rejected', (o) => {
	expect(() => mcpConfigValue({ ...mcp, ...o })).toThrow();
});

test('mcp local port follows werbot connect', () => {
	expect(mcpLocalPort('https://mcp.internal/mcp')).toBe(10443);
	expect(mcpLocalPort('https://mcp.internal:8443/mcp')).toBe(8443);
	expect(mcpLocalPort('https://mcp.internal:80/mcp')).toBe(10080);
});

const site = (o: Partial<Parameters<typeof siteConfigValue>[0]> = {}) =>
	siteConfigValue({ upstream: 'https://grafana.example.test', caPem: '', tlsSkipVerify: false, slug: '', jwt: false, jwtClaims: '', passAuthorization: false, logBodies: false, allowWebsocket: true, ...o });

test('site value is packed with its type url and carries every field', () => {
	const v = site({ upstream: 'h2c://app.example.test:8080', slug: 'grafana', jwt: true, jwtClaims: 'email, groups', passAuthorization: true, logBodies: true, tlsSkipVerify: true, caPem: 'PEM' });
	expect(v.config?.typeUrl).toBe('type.googleapis.com/werbot.connector.site.v1.Config');
	const c = anyUnpack(v.config!, SiteConfigSchema) as { upstream: string; slug: string; jwt: boolean; jwtClaims: string[]; passAuthorization: boolean; logBodies: boolean; allowWebsocket: boolean; tlsSkipVerify: boolean; caPem: string };
	expect(c).toMatchObject({ upstream: 'h2c://app.example.test:8080', slug: 'grafana', jwt: true, jwtClaims: ['email', 'groups'], passAuthorization: true, logBodies: true, allowWebsocket: true, tlsSkipVerify: true, caPem: 'PEM' });
});

test('site value throws on an upstream the server would refuse', () => {
	expect(() => site({ upstream: 'ftp://app.example.test' })).toThrow();
	expect(() => site({ upstream: 'not a url' })).toThrow();
	expect(() => site({ upstream: 'https://' })).toThrow();
});

test('site jwt claims are sent only with jwt on', () => {
	const claims = (jwt: boolean) => (anyUnpack(site({ jwt, jwtClaims: 'email' }).config!, SiteConfigSchema) as { jwtClaims: string[] }).jwtClaims;
	expect(claims(true)).toEqual(['email']);
	expect(claims(false)).toEqual([]);
});

test('a new site resource allows WebSocket by default', () => {
	expect(siteDefaults.allowWebsocket).toBe(true);
});
