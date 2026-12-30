import { create } from '@bufbuild/protobuf';
import { expect, test } from 'vitest';
import { GetFeaturesResponseSchema } from '#lib/gen/werbot/v1/system_pb.js';
import { LIMITS, limitBanners, limitLabel, limitRows, period, planLimitName, ownStorageAllowed } from './limits.js';

const features = (planLimits: Record<string, bigint>, humans = 0n, agents = 0n) =>
	create(GetFeaturesResponseSchema, { planLimits, usagePeriod: { humans, agents } });
const humansText = 'Active people: 5 of 5 on your plan. New members cannot join; current access keeps working.';
const agentsText = 'Active agents: 3 of 2 on your plan. New agents cannot be added; current access keeps working.';

test('owner and admin see a banner for a full limit', () => {
	const full = features({ active_humans: 5n, active_agents: 2n }, 5n, 3n);
	for (const role of ['owner', 'admin']) {
		expect(limitBanners(full, role)).toEqual([
			{ tone: 'warning', text: humansText },
			{ tone: 'warning', text: agentsText }
		]);
	}
});

test('no banner below the limit, for a member, without a limit or without counts', () => {
	expect(limitBanners(features({ active_humans: 5n }, 4n), 'owner')).toEqual([]);
	const full = features({ active_humans: 5n }, 5n);
	expect(limitBanners(full, 'owner')).toHaveLength(1);
	expect(limitBanners(full, 'member')).toEqual([]);
	expect(limitBanners(full, '')).toEqual([]);
	expect(limitBanners(features({ of_a_newer_server: 0n, gateway_pools: 0n }, 5n, 5n), 'owner')).toEqual([]);
	expect(limitBanners(create(GetFeaturesResponseSchema, { planLimits: { active_humans: 0n } }), 'owner')).toEqual([]);
});

test('a limit of 0 is a limit', () => {
	expect(limitBanners(features({ active_agents: 0n }), 'owner')).toHaveLength(1);
});

test('planLimitName reads the limit of a refusal', () => {
	expect(planLimitName('plan limit reached: gateway_pools')).toBe('gateway_pools');
	expect(planLimitName('plan limit reached: ')).toBeNull();
	expect(planLimitName('last instance admin: failed precondition')).toBeNull();
	expect(planLimitName('create agent: plan limit reached: active_agents')).toBeNull();
});

test('every limit has a label; an unknown one shows its name', () => {
	for (const l of LIMITS) expect(limitLabel(l)).not.toBe(l);
	expect(limitLabel('of_a_newer_server')).toBe('of_a_newer_server');
	expect(limitLabel('toString')).toBe('toString');
});

test('a period ends now and counts today', () => {
	const now = new Date('2026-12-22T00:30:00Z');
	expect(period(now, 30)).toEqual({ from: new Date('2026-11-23T00:30:00Z'), to: now });
	expect(period(now, 1)).toEqual({ from: now, to: now });
	expect(period(now, 365).from).toEqual(new Date('2025-12-23T00:30:00Z'));
});

test('a known plan shows each limit as a value or Unlimited, an unknown plan shows none', () => {
	const rows = (planState: string, planLimits: Record<string, bigint> = {}) => limitRows(create(GetFeaturesResponseSchema, { planState, planLimits }));
	expect(rows('', { gateway_pools: 3n })).toEqual([]);
	expect(rows('active').map((r) => r.value)).toEqual([...Array(LIMITS.length - 1).fill('Unlimited'), 'Included']);
	const free = rows('free', { gateway_pools: 0n, own_storage: 0n, child_organizations: 3n, of_a_newer_server: 7n });
	expect(free).toHaveLength(LIMITS.length);
	expect(free.filter((r) => r.value !== 'Unlimited')).toEqual([
		{ label: 'Gateway pools', value: '0' },
		{ label: 'Own recording bucket', value: 'Not included' }
	]);
	expect(rows('active', { own_storage: 1n }).at(-1)).toEqual({ label: 'Own recording bucket', value: 'Included' });
});

test('the limit own_storage forbids an own bucket at 0 only', () => {
	expect(ownStorageAllowed(undefined)).toBe(true);
	expect(ownStorageAllowed(1n)).toBe(true);
	expect(ownStorageAllowed(0n)).toBe(false);
});
