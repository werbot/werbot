import { expect, test } from 'vitest';
import { canExplain, visible } from './features';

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

test('canExplain', () => {
	const on = { llmConfigured: true };
	expect(canExplain({ kind: 'plan', canDecide: true }, on)).toBe(true);
	expect(canExplain({ kind: 'command', canDecide: true }, on)).toBe(true);
	expect(canExplain({ kind: 'plan', canDecide: true }, { llmConfigured: false })).toBe(false);
	expect(canExplain({ kind: 'access', canDecide: true }, on)).toBe(false);
	expect(canExplain({ kind: 'command', canDecide: false }, on)).toBe(false);
});
