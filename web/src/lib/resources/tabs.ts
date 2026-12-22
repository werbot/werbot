import { isConsole } from '#lib/apps/console.js';
import type { TabOption } from '#lib/ui/index.js';
import { tabLinks } from '#lib/tabs.js';
import { m } from '#lib/paraglide/messages.js';

/** The tabs of /resources/<id> and its mcp-tools page: links, the tools of an mcp resource on their own route.
 * A cloud console has no gateway, so no credential and no host key; its rules are checked when it opens. */
export const resourceTabs = (id: string, type?: string): TabOption[] =>
	tabLinks(
		`/resources/${id}`,
		[
			{ value: 'settings', label: m.resources_tab_settings() },
			{ value: 'credentials', label: m.resources_tab_credentials() },
			{ value: 'rules', label: m.resources_tab_rules() },
			{ value: 'access', label: m.resources_tab_access() },
			{ value: 'host_key', label: m.resources_tab_host_key() },
			...(type === 'mcp' ? [{ value: 'tools', label: m.mcp_tools_title(), href: `/resources/${id}/mcp-tools` }] : [])
		].filter((o) => !isConsole(type) || (o.value !== 'credentials' && o.value !== 'host_key'))
	);
