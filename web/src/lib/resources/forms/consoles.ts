import { create } from '@bufbuild/protobuf';
import { anyIs, anyPack, anyUnpack, type Duration } from '@bufbuild/protobuf/wkt';
import { isConsole } from '#lib/apps/console.js';
import { ConfigSchema as AzureConfigSchema } from '#lib/gen/werbot/connector/azure_portal/v1/azure_portal_pb.js';
import { ConfigSchema as GcpConfigSchema } from '#lib/gen/werbot/connector/gcp_console/v1/gcp_console_pb.js';
import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
import { m } from '#lib/paraglide/messages.js';
import type { ConfigValue } from './index';
import AzurePortalConfigForm from './AzurePortalConfigForm.svelte';
import GcpConsoleConfigForm from './GcpConsoleConfigForm.svelte';

export const consoleForms = { gcp_console: GcpConsoleConfigForm, azure_portal: AzurePortalConfigForm };

type SessionFields = { gatewayId: string; idleTimeout?: Duration; maxDuration?: Duration };

/** A console has no gateway: it is saved without a pool and without session limits. */
export const withoutGateway = <T extends SessionFields>(type: string, values: T): T =>
	isConsole(type) ? { ...values, gatewayId: '', idleTimeout: undefined, maxDuration: undefined } : values;

/** What both console types have; the empty format and attributes are the server's defaults. */
export type ConsoleFields = {
	spEntityId: string;
	acsUrl: string;
	nameIdFormat: string;
	/** one "name = source" per line */
	attributes: string;
};

export const nameIdFormats = [
	{ value: 'urn:oasis:names:tc:SAML:2.0:nameid-format:persistent', label: m.resources_console_name_id_persistent },
	{ value: 'urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress', label: m.resources_console_name_id_email },
	{ value: 'urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified', label: m.resources_console_name_id_unspecified }
];

const SOURCES = ['email', 'name', 'groups', 'user_id', 'org_id'];

/** The attributes of the text area; throws the reason of a line the server would refuse. The source is after the last "=". */
export function parseAttributes(text: string): Record<string, string> {
	const out: Record<string, string> = {};
	for (const line of text.split('\n').filter((l) => l.trim())) {
		const at = line.lastIndexOf('=');
		const [name, source] = [line.slice(0, at).trim(), line.slice(at + 1).trim()];
		if (at < 0 || !name || !SOURCES.includes(source)) throw new Error(m.resources_console_attributes_invalid());
		out[name] = source;
	}
	return out;
}

export const attributesText = (attributes: Record<string, string>) =>
	Object.entries(attributes)
		.map(([name, source]) => `${name} = ${source}`)
		.join('\n');

const EMAIL_CLAIM = 'http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress';

/** parseAttributes for Azure: the server lets the emailaddress claim carry the email only (internal/connector/azure_portal). */
export function parseAzureAttributes(text: string): Record<string, string> {
	const out = parseAttributes(text);
	if (Object.entries(out).some(([name, source]) => name.toLowerCase() === EMAIL_CLAIM && source !== 'email'))
		throw new Error(m.resources_azure_portal_email_claim());
	return out;
}

function shared(v: ConsoleFields, parse = parseAttributes) {
	const [spEntityId, acsUrl] = [v.spEntityId.trim(), v.acsUrl.trim()];
	if (acsUrl && !acsUrl.startsWith('https://')) throw new Error('the ACS URL is https');
	return { spEntityId, acsUrl, nameIdFormat: v.nameIdFormat, attributes: parse(v.attributes) };
}

export function gcpConsoleConfigValue(v: ConsoleFields): ConfigValue {
	const fields = shared(v);
	if (!fields.spEntityId || !fields.acsUrl) throw new Error('entity ID and ACS URL required');
	return { config: anyPack(GcpConfigSchema, create(GcpConfigSchema, fields)) };
}

// Microsoft Entra ID: the addresses of the server's defaults (internal/connector/azure_portal)
export const AZURE_ACS = 'https://login.microsoftonline.com/login.srf';
export const azureEntityId = (tenant: string) => `https://login.microsoftonline.com/${tenant.toLowerCase()}/`;
export const isTenantId = (tenant: string) => /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(tenant);

/** The server refuses the default entity ID of another tenant, so it goes when the tenant changes. */
export const spAfterTenantChange = (spEntityId: string, oldTenant: string) =>
	spEntityId.toLowerCase() === azureEntityId(oldTenant.trim()).toLowerCase() ? '' : spEntityId;

export function azurePortalConfigValue(v: ConsoleFields & { tenantId: string }): ConfigValue {
	const fields = { ...shared(v, parseAzureAttributes), tenantId: v.tenantId.trim() };
	if (!fields.tenantId || (!fields.spEntityId && !isTenantId(fields.tenantId))) throw new Error('tenant, and for a domain an entity ID, required');
	return { config: anyPack(AzureConfigSchema, create(AzureConfigSchema, fields)) };
}

function serviceProvider({ config }: Resource) {
	if (!config) return undefined;
	if (anyIs(config, GcpConfigSchema)) return anyUnpack(config, GcpConfigSchema);
	return anyIs(config, AzureConfigSchema) ? anyUnpack(config, AzureConfigSchema) : undefined;
}

/** The names of the other consoles with this entity ID and ACS URL: a request from the cloud matches none of them then. */
export function sameServiceProvider(list: Resource[], selfId: string | undefined, spEntityId: string, acsUrl: string): string[] {
	if (!spEntityId || !acsUrl) return [];
	return list
		.filter((r) => r.id !== selfId && isConsole(r.type))
		.filter((r) => {
			const sp = serviceProvider(r);
			return sp?.spEntityId === spEntityId && sp.acsUrl === acsUrl;
		})
		.map((r) => r.name);
}
