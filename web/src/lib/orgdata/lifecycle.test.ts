import { describe, expect, test } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { canRestore, daysLeft, earliestPurge, frozenNote, orgActions, pendingBanner, stateLabel } from './lifecycle.js';

const at = (iso: string) => new Date(iso);
const NOW = at('2026-12-23T12:00:00Z');

test('the days left are rounded up and never below zero', () => {
	for (const [purgeAfter, days] of [
		['2027-01-22T12:00:00Z', 30],
		['2027-01-22T12:00:01Z', 31],
		['2026-12-23T12:00:01Z', 1],
		['2026-12-23T12:00:00Z', 0],
		['2026-12-20T00:00:00Z', 0]
	] as const) {
		expect(daysLeft(at(purgeAfter), NOW), purgeAfter).toBe(days);
	}
});

test('only an owner of an organization that waits for its deletion may try to restore it', () => {
	expect(canRestore('pending_deletion', 'owner')).toBe(true);
	for (const [state, role] of [
		['pending_deletion', 'admin'],
		['pending_deletion', 'member'],
		['suspended', 'owner'],
		['blocked', 'owner'],
		['active', 'owner'],
		['', 'owner']
	]) {
		expect(canRestore(state, role), `${state} ${role}`).toBe(false);
	}
});

test('each state has a word, and a state of a newer server shows as sent', () => {
	expect(stateLabel('active')).toBe(m.instance_orgs_state_active());
	expect(stateLabel('suspended')).toBe(m.instance_orgs_state_suspended());
	expect(stateLabel('blocked')).toBe(m.instance_orgs_state_blocked());
	expect(stateLabel('pending_deletion')).toBe(m.instance_orgs_state_pending());
	expect(stateLabel('archived')).toBe('archived');
});

test('the note of a removal shows only while the plan is frozen', () => {
	expect(frozenNote('frozen')).toBe(m.frozen_removal_note());
	for (const state of ['active', 'past_due', 'free', '', undefined]) expect(frozenNote(state), String(state)).toBe('');
});

describe('the banner of a pending deletion', () => {
	test('it counts the days, one day, and a date that has come', () => {
		expect(pendingBanner(at('2027-01-22T12:00:00Z'), NOW)).toContain('30 days at the earliest');
		expect(pendingBanner(at('2026-12-24T11:00:00Z'), NOW)).toContain('1 day at the earliest');
		expect(pendingBanner(at('2026-12-23T11:00:00Z'), NOW)).toBe(m.banner_org_deletion_due());
	});
	test('without a date it says only that the deletion waits', () => {
		expect(pendingBanner(undefined, NOW)).toBe(m.error_org_pending_deletion());
	});
});

test('an instance admin gets the actions that the state allows', () => {
	expect(orgActions('active')).toEqual(['suspend', 'block', 'delete']);
	expect(orgActions('suspended')).toEqual(['block', 'resume', 'delete']);
	expect(orgActions('blocked')).toEqual(['suspend', 'resume', 'delete']);
	expect(orgActions('pending_deletion')).toEqual(['resume']);
	expect(orgActions('archived')).toEqual([]);
});

test('the earliest purge is 30 days away', () => {
	expect(earliestPurge(NOW)).toEqual(at('2027-01-22T12:00:00Z'));
});
