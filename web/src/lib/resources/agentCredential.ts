import type { BadgeTone } from '#lib/ui/index.js';
import { m } from '#lib/paraglide/messages.js';

/** The credential slot agents use on a database resource. */
export const AGENT_SLOT = 'agent_readonly';

/** A type with a "<name>.query" action takes SQL: an agent credential slot, SQL rule tests. */
export const hasQuery = (types: readonly { name: string; actions: readonly string[] }[], type: string): boolean =>
	types.find((t) => t.name === type)?.actions.includes(`${type}.query`) ?? false;

/** A type with a "<name>.exec" action whose sessions are of other kinds runs its commands inside them, in no known working folder. */
export const hasChildExec = (types: readonly { name: string; actions: readonly string[]; kinds: readonly string[] }[], type: string): boolean =>
	types.some((t) => t.name === type && t.actions.includes(`${type}.exec`) && t.kinds.length > 0 && !t.kinds.includes('exec'));

/** A site is queried with an agent's primary credential: it has no agent slot. */
export const hasAgentSlot = (types: Parameters<typeof hasQuery>[0], type: string): boolean => type !== 'site' && hasQuery(types, type);

/** Credential kinds an agent slot takes: a password, or an API key where the type has one. */
export const agentKinds = (kinds: readonly string[]): string[] => kinds.filter((k) => k === 'password' || k === 'api_key');

// the examples of docs/databases.md: an account that can only read; PostgreSQL is the default
const roles: Record<string, string> = {
	redis: 'ACL SETUSER agent on >… ~* -@all +@read +ping',
	mongodb: 'db.getSiblingDB("admin").createUser({ user: "agent", pwd: "…", roles: [{ role: "read", db: "app" }] })',
	elasticsearch: `POST /_security/role/werbot_agent
{ "indices": [{ "names": ["*"], "privileges": ["read"] }] }
POST /_security/api_key
{ "name": "werbot-agent", "role_descriptors": { "read": { "indices": [{ "names": ["*"], "privileges": ["read"] }] } } }`
};
const sqlRole = `CREATE ROLE werbot_agent LOGIN PASSWORD '…';
GRANT CONNECT ON DATABASE app TO werbot_agent;
GRANT USAGE ON SCHEMA public TO werbot_agent;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO werbot_agent;`;
export const agentRole = (type: string): string => roles[type] ?? sqlRole;

const statuses: Record<string, { tone: BadgeTone; label: () => string }> = {
	none: { tone: 'ghost', label: m.resources_agent_status_none },
	pending: { tone: 'upcoming', label: m.resources_agent_status_pending },
	ok: { tone: 'accent', label: m.resources_agent_status_ok },
	has_write: { tone: 'alert', label: m.resources_agent_status_has_write },
	error: { tone: 'alert', label: m.resources_agent_status_error }
};

/** The badge of an agent_readonly status; empty is none, an unknown status (a newer server) is shown as sent. */
export function agentStatus(status: string): { tone: BadgeTone; text: string } {
	const s = statuses[status || 'none'];
	return s ? { tone: s.tone, text: s.label() } : { tone: 'base', text: status };
}

/** Comma separated globs, trimmed, empty items dropped. */
export const splitList = (text: string): string[] =>
	text
		.split(',')
		.map((s) => s.trim())
		.filter(Boolean);
