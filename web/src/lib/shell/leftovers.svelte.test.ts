import { Code, ConnectError } from '@connectrpc/connect';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { askLeftovers, forgetLeftovers, leftHrefs, leftoverItem, mayAsk, mayBeLeft, recheckLeftovers } from './leftovers.svelte';

const ask = vi.hoisted(() => ({ scim: vi.fn(), ssf: vi.fn(), oncall: vi.fn(), links: vi.fn(), reviews: vi.fn() }));

// stand-ins for the EE overlay
vi.mock('#lib/ext/settings.js', () => ({
	settingsSections: [
		{ href: '/settings/scim', feature: 'scim', roles: ['owner', 'admin'], leftover: ask.scim },
		{ href: '/settings/ssf', feature: 'ssf', roles: ['owner'], leftover: ask.ssf },
		{ href: '/settings/oncall', feature: 'oncall', leftover: ask.oncall },
		{ href: '/settings/rotation', feature: 'rotation' }
	]
}));
vi.mock('#lib/ext/nav.js', () => ({
	navItems: [
		{ href: '/profile/links', feature: ['chatops', 'itsm'], leftover: ask.links, ownLeftover: true },
		// no roles, yet not a member's own: its list is an owner's or admin's
		{ href: '/ee/reviews', feature: 'access_reviews', leftover: ask.reviews }
	]
}));

const plan = { features: ['oncall'], planState: 'active', status: 'valid' };
const owner = { user: 'u', org: 'o', role: 'owner' };
const refused = () => Promise.reject(new ConnectError('feature not licensed', Code.PermissionDenied));
const down = () => Promise.reject(new ConnectError('try later', Code.Unavailable));
const calls = () => [ask.scim, ask.ssf, ask.oncall, ask.links, ask.reviews].map((f) => f.mock.calls.length);
const settled = () => new Promise((r) => setTimeout(r));
const shown = () => leftHrefs(owner, plan).toSorted();

beforeEach(() => {
	forgetLeftovers();
	for (const f of Object.values(ask)) f.mockReset().mockResolvedValue([]);
});
afterEach(() => vi.useRealTimers());

test('mayAsk: with a license and a plan, by an owner or admin, or by anyone for their own', () => {
	expect(mayAsk(plan, 'owner')).toBe(true);
	expect(mayAsk(plan, 'admin')).toBe(true);
	expect(mayAsk(plan, 'member')).toBe(false);
	expect(mayAsk(plan, 'member', true)).toBe(true);
	expect(mayAsk({ ...plan, planState: '' }, 'owner', true)).toBe(false);
	expect(mayAsk({ ...plan, status: 'none' }, 'owner', true)).toBe(false);
});

test('mayBeLeft: the pages of lacking functions the role could see', () => {
	expect(mayBeLeft(plan, 'owner')).toEqual(['/profile/links', '/ee/reviews', '/settings/scim', '/settings/ssf']);
	expect(mayBeLeft(plan, 'admin')).toEqual(['/profile/links', '/ee/reviews', '/settings/scim']);
	expect(mayBeLeft(plan, 'member')).toEqual(['/profile/links']);
	expect(mayBeLeft({ ...plan, planState: '' }, 'owner')).toEqual([]);
});

test('leftoverItem: only a page that may have something left', () => {
	expect(leftoverItem('/settings/scim')?.leftover).toBe(ask.scim);
	expect(leftoverItem('/settings/rotation')).toBeUndefined();
});

test('keeps the pages with something; a refused one shows nothing', async () => {
	ask.scim.mockResolvedValue([{}]);
	ask.ssf.mockImplementation(refused);
	askLeftovers(owner, plan);
	expect(shown()).toEqual([]);
	await settled();
	expect(shown()).toEqual(['/settings/scim']);
	expect(calls()).toEqual([1, 1, 0, 1, 1]);
});

test('a member is asked about their own only', async () => {
	ask.links.mockResolvedValue([{}]);
	const member = { ...owner, role: 'member' };
	askLeftovers(member, plan);
	await settled();
	expect(calls()).toEqual([0, 0, 0, 1, 0]);
	expect(leftHrefs(member, plan)).toEqual(['/profile/links']);
});

test('asks nothing without a plan and for an organization that has everything', async () => {
	askLeftovers(owner, { ...plan, planState: '' });
	askLeftovers(owner, { ...plan, features: ['scim', 'ssf', 'oncall', 'chatops', 'access_reviews'] });
	await settled();
	expect(calls()).toEqual([0, 0, 0, 0, 0]);
});

test('asks once, and after a removal only the page concerned', async () => {
	ask.scim.mockResolvedValue([{}]);
	ask.links.mockResolvedValue([{}]);
	askLeftovers(owner, plan);
	askLeftovers(owner, { ...plan });
	await settled();
	expect(calls()).toEqual([1, 1, 0, 1, 1]);

	ask.scim.mockResolvedValue([]);
	recheckLeftovers('/settings/scim');
	askLeftovers(owner, plan);
	// the old entry stays until the new answer: the menu does not jump
	expect(shown()).toEqual(['/profile/links', '/settings/scim']);
	await settled();
	expect(calls()).toEqual([2, 1, 0, 1, 1]);
	expect(shown()).toEqual(['/profile/links']);
});

test('a failed read keeps the old entry and is asked again at the next call, not by itself', async () => {
	ask.scim.mockResolvedValue([{}]);
	askLeftovers(owner, plan);
	await settled();
	ask.scim.mockImplementation(down);
	recheckLeftovers('/settings/scim');
	askLeftovers(owner, plan);
	await settled();
	await settled();
	expect(shown()).toEqual(['/settings/scim']);
	expect(ask.scim).toHaveBeenCalledTimes(2);

	ask.scim.mockResolvedValue([]);
	askLeftovers(owner, plan); // the next page
	await settled();
	expect(calls()).toEqual([3, 1, 0, 1, 1]);
	expect(shown()).toEqual([]);
});

test('a read that never answers hides only its own entry and times out', async () => {
	vi.useFakeTimers();
	ask.scim.mockReturnValue(new Promise(() => {}));
	ask.links.mockResolvedValue([{}]);
	askLeftovers(owner, plan);
	await vi.advanceTimersByTimeAsync(999);
	expect(shown()).toEqual([]);
	await vi.advanceTimersByTimeAsync(1);
	expect(shown()).toEqual(['/profile/links']);
	askLeftovers(owner, plan);
	expect(ask.scim).toHaveBeenCalledTimes(1);

	await vi.advanceTimersByTimeAsync(10_000);
	askLeftovers(owner, plan);
	expect(ask.scim).toHaveBeenCalledTimes(2);
});

test('an answer that arrives after an organization switch is dropped', async () => {
	let answer!: (l: object[]) => void;
	ask.scim.mockReturnValueOnce(new Promise((r) => (answer = r)));
	askLeftovers(owner, plan);
	askLeftovers({ ...owner, org: 'other' }, plan);
	await settled();
	answer([{}]);
	await settled();
	expect(leftHrefs(owner, plan)).toEqual([]);
	expect(leftHrefs({ ...owner, org: 'other' }, plan)).toEqual([]);
});

test('another user sees nothing of what was found, and signing out forgets it', async () => {
	ask.links.mockResolvedValue([{}]);
	askLeftovers(owner, plan);
	await settled();
	expect(leftHrefs({ ...owner, user: 'v' }, plan)).toEqual([]);
	expect(leftHrefs({ ...owner, org: 'z' }, plan)).toEqual([]);
	// a role taken away: what an admin found is not shown to the member
	expect(leftHrefs({ ...owner, role: 'member' }, plan)).toEqual([]);

	forgetLeftovers();
	expect(shown()).toEqual([]);
	askLeftovers(owner, plan);
	expect(ask.links).toHaveBeenCalledTimes(2);
});

test('another user of the same organization is asked afresh', async () => {
	askLeftovers(owner, plan);
	askLeftovers({ ...owner, user: 'v' }, plan);
	expect(ask.links).toHaveBeenCalledTimes(2);
});

test('answers show together once all are in; after a second what is there shows and later ones are added', async () => {
	vi.useFakeTimers();
	const late = () => {
		let answer!: (l: object[]) => void;
		const read = new Promise<object[]>((r) => (answer = r));
		return { read, answer: () => answer([{}]) };
	};
	const [links, scim] = [late(), late()];
	ask.links.mockReturnValue(links.read);
	ask.scim.mockReturnValue(scim.read);
	askLeftovers(owner, plan);
	links.answer();
	await vi.advanceTimersByTimeAsync(500);
	expect(shown()).toEqual([]);
	scim.answer();
	await vi.advanceTimersByTimeAsync(0);
	expect(shown()).toEqual(['/profile/links', '/settings/scim']);

	forgetLeftovers();
	const slow = late();
	ask.scim.mockReturnValue(slow.read);
	ask.ssf.mockReturnValue(late().read); // still out when the other one is added
	ask.links.mockResolvedValue([{}]);
	askLeftovers(owner, plan);
	await vi.advanceTimersByTimeAsync(1_000);
	expect(shown()).toEqual(['/profile/links']);
	slow.answer();
	await vi.advanceTimersByTimeAsync(0);
	expect(shown()).toEqual(['/profile/links', '/settings/scim']);
});

test('the entry goes with the license and the plan, without a new read; a new license is asked afresh', async () => {
	const bare = { ...plan, features: [] };
	ask.scim.mockResolvedValue([{}]);
	askLeftovers(owner, bare);
	await settled();
	expect(leftHrefs(owner, bare)).toEqual(['/settings/scim']);
	for (const gone of [{ ...bare, status: 'none' }, { ...bare, planState: '' }]) {
		expect(leftHrefs(owner, gone)).toEqual([]);
	}

	ask.scim.mockImplementation(refused);
	askLeftovers(owner, { ...bare, status: 'none' });
	expect(ask.scim).toHaveBeenCalledTimes(1);
	// the same functions under another license: what was found is asked again
	askLeftovers(owner, bare);
	await settled();
	expect(leftHrefs(owner, bare)).toEqual([]);
});
