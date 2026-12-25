import { expect, test } from 'vitest';
import { agentKinds, agentRole, agentStatus, hasAgentSlot, hasChildExec, hasQuery, splitList } from './agentCredential';

const types = [
	{ name: 'postgres', actions: ['postgres.connect', 'postgres.query'] },
	{ name: 'ssh', actions: ['ssh.connect', 'ssh.exec'] }
];

test('only a type with its query action takes SQL', () => {
	expect(hasQuery(types, 'postgres')).toBe(true);
	expect(hasQuery(types, 'ssh')).toBe(false);
	expect(hasQuery(types, 'unknown')).toBe(false);
	expect(hasQuery([{ name: 'x', actions: ['postgres.query'] }], 'x')).toBe(false);
});

test('only a type whose sessions are no commands runs them inside a session', () => {
	const rt = [
		{ name: 'kubernetes', actions: ['kubernetes.connect', 'kubernetes.exec', 'kubernetes.shell'], kinds: ['http'] },
		{ name: 'ssh', actions: ['ssh.connect', 'ssh.exec'], kinds: ['terminal', 'exec'] },
		{ name: 'site', actions: ['site.connect'], kinds: ['http'] },
		{ name: 'nokinds', actions: ['nokinds.exec'], kinds: [] }
	];
	expect(rt.filter((t) => hasChildExec(rt, t.name)).map((t) => t.name)).toEqual(['kubernetes']);
	expect(hasChildExec(rt, 'unknown')).toBe(false);
});

test('a site takes queries but has no agent slot', () => {
	const rt = [{ name: 'site', actions: ['site.connect', 'site.query'] }, ...types];
	expect(hasQuery(rt, 'site')).toBe(true);
	expect(hasAgentSlot(rt, 'site')).toBe(false);
	expect(hasAgentSlot(rt, 'postgres')).toBe(true);
	expect(hasAgentSlot(rt, 'ssh')).toBe(false);
});

test('agent statuses map to badge tones', () => {
	expect(agentStatus('ok').tone).toBe('accent');
	expect(agentStatus('pending').tone).toBe('upcoming');
	expect(agentStatus('has_write').tone).toBe('alert');
	expect(agentStatus('error').tone).toBe('alert');
	expect(agentStatus('none').tone).toBe('ghost');
	expect(agentStatus('')).toEqual(agentStatus('none'));
	expect(agentStatus('future')).toEqual({ tone: 'base', text: 'future' });
});

test('lists split on commas and drop empty items', () => {
	expect(splitList(' public.secrets ,, *.tokens ,')).toEqual(['public.secrets', '*.tokens']);
	expect(splitList('')).toEqual([]);
});

test('an agent slot takes a password or an api key only', () => {
	expect(agentKinds(['password', 'api_key'])).toEqual(['password', 'api_key']);
	expect(agentKinds(['password', 'client_cert'])).toEqual(['password']);
});

test('each database type shows its own read-only example', () => {
	expect(agentRole('redis')).toContain('ACL SETUSER');
	expect(agentRole('mongodb')).toContain('"read"');
	expect(agentRole('elasticsearch')).toContain('_security/role');
	expect(agentRole('postgres')).toContain('CREATE ROLE');
});
