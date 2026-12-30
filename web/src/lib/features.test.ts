import { expect, test } from 'vitest';
import type { Component } from 'svelte';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { canExplain, roleName, visible, visiblePanels } from './features';

test('visible', () => {
	expect(visible({}, { features: [] }, 'member')).toBe(true);
	expect(visible({ feature: 'saml' }, { features: ['saml'] }, 'member')).toBe(true);
	expect(visible({ feature: 'saml' }, { features: [] }, 'member')).toBe(false);
	expect(visible({ roles: ['owner'] }, { features: [] }, 'owner')).toBe(true);
	expect(visible({ roles: ['owner'] }, { features: [] }, 'admin')).toBe(false);
	expect(visible({ feature: 'saml', roles: [] }, { features: ['saml'] }, 'admin')).toBe(true);
});

test('visible with a feature list needs any one of them', () => {
	expect(visible({ feature: ['chatops', 'oncall'] }, { features: ['oncall'] }, 'member')).toBe(true);
	expect(visible({ feature: ['chatops', 'oncall'] }, { features: ['chatops'] }, 'member')).toBe(true);
	expect(visible({ feature: ['chatops', 'oncall'] }, { features: ['saml'] }, 'member')).toBe(false);
	expect(visible({ feature: [] }, { features: [] }, 'member')).toBe(true);
});

// the plan lacks the function: the page stays while something is left of it (#lib/shell/leftovers)
test('visible with something left of a page', () => {
	const item = { href: '/settings/scim', feature: 'scim', roles: ['owner', 'admin'] };
	expect(visible(item, { features: ['scim'] }, 'owner')).toBe(true);
	expect(visible(item, { features: [], left: [] }, 'owner')).toBe(false);
	expect(visible(item, { features: [], left: ['/settings/ssf'] }, 'owner')).toBe(false);
	expect(visible(item, { features: [], left: ['/settings/scim'] }, 'admin')).toBe(true);
	expect(visible(item, { features: [], left: ['/settings/scim'] }, 'member')).toBe(false);
	expect(visible({ feature: 'scim' }, { features: [], left: [''] }, 'owner')).toBe(false);
});

test('canExplain', () => {
	const on = { llmConfigured: true };
	expect(canExplain({ kind: 'plan', canDecide: true }, on)).toBe(true);
	expect(canExplain({ kind: 'command', canDecide: true }, on)).toBe(true);
	expect(canExplain({ kind: 'plan', canDecide: true }, { llmConfigured: false })).toBe(false);
	expect(canExplain({ kind: 'access', canDecide: true }, on)).toBe(false);
	expect(canExplain({ kind: 'command', canDecide: false }, on)).toBe(false);
});

test('visiblePanels', () => {
	const ps = [{ feature: 'ai_assistant', roles: ['owner' as const], component: {} as Component<{ item: string }> }];
	expect(visiblePanels(ps, { features: ['ai_assistant'] }, 'owner')).toEqual(ps);
	expect(visiblePanels(ps, { features: ['ai_assistant'] }, 'member')).toEqual([]);
	expect(visiblePanels(ps, { features: [] }, 'owner')).toEqual([]);
});

test('roleName', () => {
	expect(roleName(Role.OWNER)).toBe('owner');
	expect(roleName(Role.ADMIN)).toBe('admin');
	expect(roleName(Role.MEMBER)).toBe('member');
	expect(roleName(99 as Role)).toBe('');
});
