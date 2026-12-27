import { expect, test } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { removalText } from './removal.js';

const runs = (...n: number[]) => n.map((activeSessions) => ({ activeSessions }));

test('the question names the sessions that will end', () => {
	expect(removalText('Delete?', runs(2, 0, 3))).toBe('Delete? 5 sessions are going on and will end. This can take up to 10 seconds.');
	expect(removalText('Delete?', runs(1))).toBe('Delete? 1 session is going on and will end. This can take up to 10 seconds.');
	expect(removalText('Delete?', runs(0, 0))).toBe('Delete?');
	expect(removalText('Delete?', [])).toBe('Delete?');
});

test('the toast says how many ends are not confirmed', () => {
	expect(m.gateways_delete_unconfirmed({ count: 1 })).toContain('1 session.');
	expect(m.gateways_delete_unconfirmed({ count: 3 })).toContain('3 sessions.');
});
