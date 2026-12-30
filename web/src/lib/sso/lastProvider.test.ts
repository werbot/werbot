import { expect, test } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { lastProviderWarning, leftoverProviderWarning } from './lastProvider.js';

const on = { id: 'a', enabled: true };
const rest =
	'People without a Werbot password cannot sign in after their sessions end, and a password reset sends them nothing. ' +
	'If single sign-on is required, only owners can sign in with a password. Before you go on, make sure that an owner has a Werbot password.';

test('switching off or deleting the last provider that can sign in warns', () => {
	const text = `This is the last way to sign in with a provider. ${rest}`;
	expect(lastProviderWarning(on, [{ id: 'a' }])).toBe(text);
	// it cannot sign in as things are (the plan lacks its kind) and no other can
	expect(lastProviderWarning(on, [])).toBe(text);
});

test('the sentence about required single sign-on stays unless the page knows that it is not required', () => {
	expect(lastProviderWarning(on, [], true)).toContain(m.sso_lockout_required());
	expect(lastProviderWarning(on, [], undefined)).toContain(m.sso_lockout_required());
	expect(lastProviderWarning(on, [], false)).not.toContain(m.sso_lockout_required());
});

test('a leftover signs nobody in: it says that no other provider is switched on', () => {
	expect(leftoverProviderWarning(on, [{ id: 'a' }])).toBe(`No other provider is switched on. ${rest}`);
	expect(leftoverProviderWarning(on, [{ id: 'a' }, { id: 'b' }])).toBe('');
});

test('no warning while another provider is there, for a provider that is off, or for none', () => {
	for (const warning of [lastProviderWarning, leftoverProviderWarning]) {
		expect(warning(on, [{ id: 'a' }, { id: 'b' }])).toBe('');
		expect(warning(on, [{ id: 'b' }])).toBe('');
		expect(warning({ id: 'a', enabled: false }, [])).toBe('');
		expect(warning(null, [])).toBe('');
		expect(warning(undefined, [])).toBe('');
	}
});
