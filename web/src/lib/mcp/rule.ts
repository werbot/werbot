// Tool rules of an mcp resource are custom Cedar policies (stage 11) named
// mcp-<resource>-<n>: no table of their own, the policies page edits them too.

export type ToolRule = {
	resourceId: string;
	subject: { kind: 'all_users' | 'user' | 'team' | 'all_agents'; id?: string };
	toolGlob: string;
	effect: 'deny' | 'approval' | 'allow_agents';
};

// A tool glob is a tool name with * wildcards: nothing in it needs Cedar escaping.
const globRe = /^[A-Za-z0-9_.*-]{1,128}$/;
// Ids are UUIDs; anything that could close the Cedar string is refused.
const idRe = /^[A-Za-z0-9-]{1,64}$/;
// The custom policy name limit (63) leaves room for "-<n>" up to 9999.
const maxResourcePart = 54;

function id(v: string | undefined): string {
	if (!v || !idRe.test(v)) throw new Error('invalid id');
	return v;
}

function principal(s: ToolRule['subject']): string {
	switch (s.kind) {
		case 'all_users':
			return 'principal is Werbot::User';
		case 'user':
			return `principal == Werbot::User::"${id(s.id)}"`;
		case 'team':
			return `principal in Werbot::Team::"${id(s.id)}"`;
		case 'all_agents':
			return 'principal is Werbot::Agent';
	}
}

/** The Cedar text of r: deny is a forbid, approval a forbid with the approval obligation (plus the agents' permit), allow_agents a permit for every agent. Throws on a glob outside ^[A-Za-z0-9_.*-]{1,128}$ or a bad id. */
export function toolRuleCedar(r: ToolRule): string {
	if (!globRe.test(r.toolGlob)) throw new Error('invalid tool glob');
	const scope = `action == Werbot::Action::"mcp.call", resource == Werbot::Resource::"${id(r.resourceId)}")`;
	const when = `when { context.tool like "${r.toolGlob}" }`;
	const agents = `permit (principal is Werbot::Agent, ${scope} ${when};`;
	if (r.effect === 'allow_agents') return agents;
	const forbid = `forbid (${principal(r.subject)}, ${scope} ${when}`;
	if (r.effect === 'deny') return `${forbid};`;
	const approval = `@obligation("approval") ${forbid} unless { context.approval_granted };`;
	// an agent has no baseline permit for mcp.call: the approved call needs its own (P2 §3.4)
	return r.subject.kind === 'all_agents' ? `${approval}\n${agents}` : approval;
}

// "mcp-<resource>-": the name prefix of new rules of a resource, the resource name cut to fit.
const ruleNamePrefix = (resource: string): string => `mcp-${resource.slice(0, maxResourcePart)}-`;

/** The name of the next rule of resource: one above the highest mcp-<resource>-<n> in names. */
export function nextRuleName(resource: string, names: string[]): string {
	const prefix = ruleNamePrefix(resource);
	const used = names.map((n) => (n.startsWith(prefix) && /^\d+$/.test(n.slice(prefix.length)) ? Number(n.slice(prefix.length)) : 0));
	return prefix + (Math.max(0, ...used) + 1);
}

/** The tool rules of resourceId among policies: an mcp- name and the resource in the text, so a renamed resource keeps its rules. */
export const ownRules = <T extends { name: string; cedar: string }>(policies: T[], resourceId: string): T[] =>
	policies.filter((p) => p.name.startsWith('mcp-') && p.cedar.includes(`Werbot::Resource::"${resourceId}"`));
