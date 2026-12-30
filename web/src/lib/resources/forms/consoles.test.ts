import { create } from '@bufbuild/protobuf';
import { anyPack, anyUnpack, DurationSchema } from '@bufbuild/protobuf/wkt';
import { expect, test } from 'vitest';
import { ConfigSchema as AzureConfigSchema } from '#lib/gen/werbot/connector/azure_portal/v1/azure_portal_pb.js';
import { ConfigSchema as GcpConfigSchema } from '#lib/gen/werbot/connector/gcp_console/v1/gcp_console_pb.js';
import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
import { m } from '#lib/paraglide/messages.js';
import { resourceTabs } from '../tabs.js';
import {
	AZURE_ACS,
	attributesText,
	azureEntityId,
	azurePortalConfigValue,
	gcpConsoleConfigValue,
	parseAttributes,
	parseAzureAttributes,
	sameServiceProvider,
	spAfterTenantChange,
	withoutGateway
} from './consoles.js';

const TENANT = '0a1b2c3d-0000-4000-8000-000000000001';
const OTHER = '0a1b2c3d-0000-4000-8000-000000000002';
const gcp = { spEntityId: ' https://sp.example.test/pool ', acsUrl: 'https://acs.example.test/acs', nameIdFormat: '', attributes: '' };

test('attributes are "name = source" lines, a name may hold ":", "/" and "="', () => {
	const text = ' http://claims.example.test/ws/emailaddress = email \n\na=b=groups\r\n';
	expect(parseAttributes(text)).toEqual({ 'http://claims.example.test/ws/emailaddress': 'email', 'a=b': 'groups' });
	expect(parseAttributes(attributesText({ mail: 'email', team: 'groups' }))).toEqual({ mail: 'email', team: 'groups' });
	expect(parseAttributes('')).toEqual({});
	for (const bad of ['mail', '= email', 'mail = password']) expect(() => parseAttributes(bad), bad).toThrow();
});

test('a gcp console needs an entity ID and an https ACS URL', () => {
	const config = anyUnpack(gcpConsoleConfigValue(gcp).config!, GcpConfigSchema)!;
	expect([config.spEntityId, config.acsUrl, config.attributes]).toEqual(['https://sp.example.test/pool', gcp.acsUrl, {}]);
	for (const bad of [{ spEntityId: ' ' }, { acsUrl: '' }, { acsUrl: 'http://acs.example.test/' }, { attributes: 'x' }])
		expect(() => gcpConsoleConfigValue({ ...gcp, ...bad }), JSON.stringify(bad)).toThrow();
});

test('an azure portal takes a tenant id without addresses, a domain needs an entity ID', () => {
	const empty = { spEntityId: '', acsUrl: '', nameIdFormat: '', attributes: '' };
	const config = anyUnpack(azurePortalConfigValue({ ...empty, tenantId: ` ${TENANT} ` }).config!, AzureConfigSchema)!;
	expect([config.tenantId, config.spEntityId, config.acsUrl]).toEqual([TENANT, '', '']);
	expect(() => azurePortalConfigValue({ ...empty, tenantId: '' })).toThrow();
	expect(() => azurePortalConfigValue({ ...empty, tenantId: 'contoso.example.test' })).toThrow();
	expect(azurePortalConfigValue({ ...empty, tenantId: 'contoso.example.test', spEntityId: 'urn:x' }).config).toBeDefined();
});

test('the azure emailaddress claim takes the email only, and the reason of a refusal is told', () => {
	const claim = 'http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress';
	const empty = { tenantId: TENANT, spEntityId: '', acsUrl: '', nameIdFormat: '' };
	expect(parseAzureAttributes(`${claim} = email\ndisplay = name`)).toEqual({ [claim]: 'email', display: 'name' });
	for (const name of [claim, claim.toUpperCase()]) {
		expect(() => parseAzureAttributes(`${name} = name`)).toThrow(m.resources_azure_portal_email_claim());
		expect(() => azurePortalConfigValue({ ...empty, attributes: `${name} = name` })).toThrow();
	}
	expect(() => parseAzureAttributes('mail')).toThrow(m.resources_console_attributes_invalid());
	expect(gcpConsoleConfigValue({ ...gcp, attributes: `${claim} = name` }).config).toBeDefined();
});

test('a new tenant clears the default entity ID of the old one, and nothing else', () => {
	expect(spAfterTenantChange(azureEntityId(TENANT), TENANT)).toBe('');
	expect(spAfterTenantChange(azureEntityId(TENANT).toUpperCase(), TENANT)).toBe('');
	expect(spAfterTenantChange('urn:federation:MicrosoftOnline', TENANT)).toBe('urn:federation:MicrosoftOnline');
	expect(spAfterTenantChange(azureEntityId(OTHER), TENANT)).toBe(azureEntityId(OTHER));
});

test('another console with the same entity ID and ACS URL is named, this one and other pairs are not', () => {
	const sp = 'urn:federation:MicrosoftOnline';
	const resource = (id: string, type: string, config: Resource['config']) => ({ id, name: id, type, config }) as Resource;
	const azure = (id: string, spEntityId: string, acsUrl = AZURE_ACS) =>
		resource(id, 'azure_portal', anyPack(AzureConfigSchema, create(AzureConfigSchema, { spEntityId, acsUrl })));
	const list = [
		azure('self', sp),
		azure('twin', sp),
		azure('other-entity', 'urn:other'),
		azure('other-acs', sp, 'https://acs.example.test/'),
		resource('gcp-twin', 'gcp_console', anyPack(GcpConfigSchema, create(GcpConfigSchema, { spEntityId: sp, acsUrl: AZURE_ACS }))),
		resource('web', 'site', undefined)
	];
	expect(sameServiceProvider(list, 'self', sp, AZURE_ACS)).toEqual(['twin', 'gcp-twin']);
	expect(sameServiceProvider(list, undefined, '', AZURE_ACS)).toEqual([]);
});

test('a console is saved with no pool and no session limits, any other type as entered', () => {
	const timeout = create(DurationSchema, { seconds: 60n });
	const entered = { name: 'n', gatewayId: 'pool', idleTimeout: timeout, maxDuration: timeout };
	for (const type of ['gcp_console', 'azure_portal'])
		expect(withoutGateway(type, entered)).toEqual({ name: 'n', gatewayId: '', idleTimeout: undefined, maxDuration: undefined });
	expect(withoutGateway('ssh', entered)).toBe(entered);
});

test('a console has the settings, rules and access tabs only', () => {
	expect(resourceTabs('r', 'gcp_console').map((t) => t.value)).toEqual(['settings', 'rules', 'access']);
	expect(resourceTabs('r', 'azure_portal').map((t) => t.value)).toEqual(['settings', 'rules', 'access']);
	expect(resourceTabs('r', 'ssh').map((t) => t.value)).toEqual(['settings', 'credentials', 'rules', 'access', 'host_key']);
});
