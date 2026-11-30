import { expect, test } from 'vitest';
import { nextRuleName, ownRules, toolRuleCedar, type ToolRule } from './rule';

const head = 'action == Werbot::Action::"mcp.call", resource == Werbot::Resource::"r")';
const rule = (r: Partial<ToolRule>): ToolRule => ({ resourceId: 'r', subject: { kind: 'all_users' }, toolGlob: 'delete_*', effect: 'deny', ...r });

test('deny for a team forbids the matching tools', () => {
	expect(toolRuleCedar(rule({ subject: { kind: 'team', id: 't' }, toolGlob: 'jira_*' }))).toBe(
		`forbid (principal in Werbot::Team::"t", ${head} when { context.tool like "jira_*" };`
	);
});

test('deny for one user and for every agent', () => {
	expect(toolRuleCedar(rule({ subject: { kind: 'user', id: 'u' } }))).toBe(
		`forbid (principal == Werbot::User::"u", ${head} when { context.tool like "delete_*" };`
	);
	expect(toolRuleCedar(rule({ subject: { kind: 'all_agents' } }))).toBe(
		`forbid (principal is Werbot::Agent, ${head} when { context.tool like "delete_*" };`
	);
});

test('approval for people is a forbid with the approval obligation', () => {
	expect(toolRuleCedar(rule({ effect: 'approval' }))).toBe(
		`@obligation("approval") forbid (principal is Werbot::User, ${head} when { context.tool like "delete_*" } unless { context.approval_granted };`
	);
});

test('approval for agents also permits the call once approved', () => {
	expect(toolRuleCedar(rule({ effect: 'approval', subject: { kind: 'all_agents' } }))).toBe(
		`@obligation("approval") forbid (principal is Werbot::Agent, ${head} when { context.tool like "delete_*" } unless { context.approval_granted };\n` +
			`permit (principal is Werbot::Agent, ${head} when { context.tool like "delete_*" };`
	);
});

test('allow_agents permits every agent', () => {
	expect(toolRuleCedar(rule({ effect: 'allow_agents', toolGlob: 'get_*', subject: { kind: 'all_agents' } }))).toBe(
		`permit (principal is Werbot::Agent, ${head} when { context.tool like "get_*" };`
	);
});

test('a glob outside [A-Za-z0-9_.*-]{1,128} throws', () => {
	for (const toolGlob of ['a"b', '', 'a\\b', 'a b', 'x'.repeat(129)]) expect(() => toolRuleCedar(rule({ toolGlob }))).toThrow();
	expect(toolRuleCedar(rule({ toolGlob: 'x'.repeat(128) }))).toContain('x'.repeat(128));
});

test('an id that is not a plain identifier throws', () => {
	expect(() => toolRuleCedar(rule({ subject: { kind: 'user' } }))).toThrow();
	expect(() => toolRuleCedar(rule({ subject: { kind: 'team', id: 't"' } }))).toThrow();
	expect(() => toolRuleCedar(rule({ resourceId: 'r" || true' }))).toThrow();
});

test('rule names count up per resource and fit 63 characters', () => {
	expect(nextRuleName('jira', [])).toBe('mcp-jira-1');
	expect(nextRuleName('jira', ['mcp-jira-1', 'mcp-jira-3', 'mcp-jira-x', 'mcp-jira-ops-7', 'other'])).toBe('mcp-jira-4');
	const long = nextRuleName('r'.repeat(63), []);
	expect(long.length).toBeLessThanOrEqual(63);
	expect(long).toBe(`mcp-${'r'.repeat(54)}-1`);
});

test('own rules are the mcp- policies naming the resource, whatever the resource is called now', () => {
	const cedar = (id: string) => `forbid (principal is Werbot::User, action == Werbot::Action::"mcp.call", resource == Werbot::Resource::"${id}") when { context.tool like "x" };`;
	const list = [
		{ name: 'mcp-old-name-1', cedar: cedar('r') },
		{ name: 'mcp-other-1', cedar: cedar('r2') },
		{ name: 'hand-written', cedar: cedar('r') }
	];
	expect(ownRules(list, 'r').map((p) => p.name)).toEqual(['mcp-old-name-1']);
});
