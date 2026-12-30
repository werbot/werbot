import { anyUnpack } from '@bufbuild/protobuf/wkt';
import { expect, test } from 'vitest';
import { ConfigSchema } from '#lib/gen/werbot/connector/site/v1/site_pb.js';
import { siteConfigValue, type SiteFields } from './index.js';

const fields: SiteFields = {
	upstream: 'https://git.example.test', caPem: '', tlsSkipVerify: false, slug: '', jwt: false, jwtClaims: '', passAuthorization: false, logBodies: false, allowWebsocket: true
};
const config = (o: Partial<SiteFields>) => anyUnpack(siteConfigValue({ ...fields, ...o }).config!, ConfigSchema)!;
const team = '0192a0c4-0000-7000-8000-000000000001';

test('the preset settings are sent with the config', () => {
	const c = config({ preset: 'grafana-proxy', headerSso: true, headerSsoAck: true, headerSsoAllowlist: true, roleRules: [{ teamId: team, role: 'Admin' }] });
	expect(c).toMatchObject({ preset: 'grafana-proxy', headerSsoAck: true, headerSsoAllowlist: true });
	expect(c.roleRules.map((r) => [r.teamId, r.role])).toEqual([[team, 'Admin']]);
});

test('header SSO is not sent without the acknowledgement', () => {
	expect(config({ preset: 'gitea', headerSso: true, headerSsoAck: true }).headerSsoAck).toBe(true);
	expect(() => config({ preset: 'gitea', headerSso: true, headerSsoAck: false })).toThrow();
});

test('an empty role rule is dropped, a half-filled one is refused', () => {
	expect(config({ roleRules: [{ teamId: '', role: '' }] }).roleRules).toEqual([]);
	expect(() => config({ roleRules: [{ teamId: team, role: '' }] })).toThrow();
	expect(() => config({ roleRules: [{ teamId: '', role: 'Admin' }] })).toThrow();
});
