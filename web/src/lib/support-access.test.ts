import { existsSync, readFileSync } from 'node:fs';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { expect, test, vi } from 'vitest';
import { fmt } from '#lib/format.js';
import { GetSessionResponseSchema } from '#lib/gen/werbot/v1/auth_pb.js';
import { m } from '#lib/paraglide/messages.js';
import { canDecide, hiddenText, ownAccesses, requestTime, requester, statusName, statusTone, supportBanners, tabOf } from './support-access.js';
import { load as instanceLayout } from '../routes/(app)/instance/+layout.js';

const at = (t: string) => new Date(`2026-12-01T${t}:00Z`);
const session = (...list: [string, string, string][]) =>
	create(GetSessionResponseSchema, { supportAccess: list.map(([requestId, user, end]) => ({ requestId, user, expiresAt: timestampFromDate(at(end)) })) });

test('one banner per access that the server names, the next to end first', () => {
	const list = supportBanners(session(['a', 'Ann (ann)', '12:00'], ['b', 'Bob (bob)', '11:00']));
	expect(list.map((b) => b.id)).toEqual(['b', 'a']);
	expect(list[0].text).toBe(m.support_access_banner({ user: 'Bob (bob)', time: fmt(timestampFromDate(at('11:00'))) }));
	expect(list[0].text).toContain('Support access by Bob (bob) is active until');
	// the server decides what goes on: a clock of the browser that is ahead hides nothing
	expect(supportBanners(session(['a', 'Ann', '00:00'])).map((b) => b.id)).toEqual(['a']);
	expect(supportBanners(session())).toEqual([]);
});

test('the banner of an emergency access says so', () => {
	const s = create(GetSessionResponseSchema, { supportAccess: [{ requestId: 'e', user: 'Eve (eve)', expiresAt: timestampFromDate(at('11:00')), emergency: true }] });
	const [banner] = supportBanners(s);
	expect(banner.text).toBe(m.support_access_banner_emergency({ user: 'Eve (eve)', time: fmt(timestampFromDate(at('11:00'))) }));
	expect(banner.text).toContain('Emergency support access by Eve (eve) is active until');
});

test('the banner of an MSP names it and is not one of support', () => {
	const expiresAt = timestampFromDate(at('11:00'));
	const s = create(GetSessionResponseSchema, { supportAccess: [{ requestId: 'm', user: 'Ann (ann)', expiresAt, mspName: 'Northwind' }, { requestId: 's', user: 'Bob', expiresAt: timestampFromDate(at('12:00')) }] });
	const [msp, support] = supportBanners(s);
	expect(msp).toMatchObject({ msp: true, text: m.support_access_banner_msp({ user: 'Ann (ann)', msp: 'Northwind', time: fmt(expiresAt) }) });
	expect(msp.text).toContain('MSP access by Ann (ann) of Northwind is active until');
	expect(msp.text).not.toMatch(/support/i);
	expect(support).toMatchObject({ msp: false, text: expect.stringContaining('Support access by Bob') });
});

test('status has a tone, a name and a tab', () => {
	const all = ['pending', 'active', 'denied', 'expired', 'revoked', 'ended'];
	expect(all.map(statusTone)).toEqual(['upcoming', 'accent', 'alert', 'ghost', 'alert', 'ghost']);
	expect(all.map(statusName)).toEqual(['Pending', 'Active', 'Denied', 'Expired', 'Revoked', 'Ended']);
	expect(all.map(tabOf)).toEqual(['pending', 'active', 'history', 'history', 'history', 'history']);
	// a status of a newer server shows as it is
	expect([statusName('paused'), statusTone('paused'), tabOf('paused')]).toEqual(['paused', 'ghost', 'history']);
});

test('the time of a denied request is that of the denial, else the end or the deadline', () => {
	const expiresAt = timestampFromDate(at('12:00'));
	const decidedAt = timestampFromDate(at('11:00'));
	expect(requestTime({ status: 'denied', expiresAt, decidedAt })).toBe(decidedAt);
	for (const status of ['pending', 'active', 'revoked', 'ended', 'expired']) expect(requestTime({ status, expiresAt, decidedAt })).toBe(expiresAt);
});

test('the requester is a free name and the login that says who it is', () => {
	expect(requester('Sam Smith (sam)')).toEqual({ name: 'Sam Smith', login: 'sam' });
	// a name that the server does not show leaves the login alone; a login has no bracket, a name neither
	expect(requester('sam_1-x')).toEqual({ name: '', login: 'sam_1-x' });
});

test('only an owner decides', () => {
	expect(['owner', 'admin', 'member', ''].map(canDecide)).toEqual([true, false, false, false]);
});

test('a session of support is one whose own request is among the accesses that go on', async () => {
	const s = create(GetSessionResponseSchema, { instanceAdmin: true, supportAccess: [{ requestId: 'r1' }, { requestId: 'r2' }] });
	const mine = (...ids: string[]) => vi.fn().mockResolvedValue({ requests: ids.map((id) => ({ id })) });
	// only the caller's own ids: the button that ends an access stands in no other banner
	expect(await ownAccesses(s, mine('r2'))).toEqual(['r2']);
	expect(await ownAccesses(s, mine('r2', 'r1', 'elsewhere'))).toEqual(['r1', 'r2']);
	expect(await ownAccesses(s, mine('other'))).toBeNull();
	expect(await ownAccesses(s, mine())).toBeNull();
	// what cannot be read hides the console, and ends nothing
	expect(await ownAccesses(s, vi.fn().mockRejectedValue(new Error('down')))).toEqual([]);
	// an admin of an MSP is no instance admin
	const msp = create(GetSessionResponseSchema, { user: { login: 'ann' }, supportAccess: [{ requestId: 'r1', user: 'Ann Lee (ann)', mspName: 'Northwind' }] });
	expect(await ownAccesses(msp, mine('r1'))).toEqual(['r1']);
	expect(await ownAccesses(msp, mine())).toBeNull();
	// a blocked organization answers no list: the own console stays open while somebody else is there
	const blocked = create(GetSessionResponseSchema, { instanceAdmin: true, organizationState: 'blocked', user: { login: 'ann' }, supportAccess: [{ requestId: 'r1', user: 'Bob (bob)' }] });
	const never = mine('r1');
	expect(await ownAccesses(blocked, never)).toBeNull();
	blocked.supportAccess[0].user = 'Ann Lee (ann)';
	expect(await ownAccesses(blocked, never)).toEqual(['r1']);
	expect(never).not.toHaveBeenCalled();
	// nobody else asks: without an access, or without the right of an instance admin while only support or the MSP admin of another login is here
	const list = mine('r1');
	msp.user!.login = 'bob';
	expect(await ownAccesses(msp, list)).toBeNull();
	expect(await ownAccesses(create(GetSessionResponseSchema, { instanceAdmin: true }), list)).toBeNull();
	expect(await ownAccesses(create(GetSessionResponseSchema, { supportAccess: [{ requestId: 'r1' }] }), list)).toBeNull();
	expect(list).not.toHaveBeenCalled();
});

test('an empty text says that it is hidden, only where the server hid it', () => {
	expect(hiddenText('ls', false)).toBe('ls');
	expect(hiddenText('', true)).toBe('Hidden from support');
	expect(hiddenText('', false)).toBe('');
});

test('the console of the installation is closed to a session of support', async () => {
	const visit = (instanceAdmin: boolean, support: boolean) => instanceLayout({ parent: async () => ({ session: { instanceAdmin }, support }) } as never);
	await expect(visit(true, false)).resolves.toBeUndefined();
	await expect(visit(true, true)).rejects.toMatchObject({ location: '/' });
	await expect(visit(false, false)).rejects.toMatchObject({ location: '/' });
});

// the emails and the window say the same words to the customer. The Enterprise build copies the email templates beside
// its web, so the test runs there too; a web tree without ../internal skips it
test.skipIf(!existsSync('../internal'))('the text for the customer is that of the emails', () => {
	const read = (name: string) => readFileSync(`../internal/notify/templates/${name}.html`, 'utf8');
	const scope = read('support_scope').replace(/^\{\{define "support_scope"\}\}|\{\{end\}\}\n?$/g, '');
	const paragraphs = (emergency: boolean) =>
		[...scope.replace(/\{\{if \.\}\}(.*?)\{\{else\}\}(.*?)\{\{end\}\}/, emergency ? '$1' : '$2').matchAll(/<p>(.*?)<\/p>/g)].map((p) =>
			p[1].replace(/<[^>]*>/g, '')
		);
	const shown = (can: string) => [m.support_access_settings_note(), can, m.support_access_not_see(), m.support_access_cannot()];
	expect(shown(m.support_access_can())).toEqual(paragraphs(false));
	expect(shown(m.support_access_can_emergency())).toEqual(paragraphs(true));
	// no promise about recordings to an emergency access
	expect(m.support_access_can_emergency()).not.toContain('watch');
	expect(read('support_access_requested')).toContain(m.support_access_denial_note());
});

test.skipIf(!existsSync('../internal'))('the text about an MSP admin is that of the emails', () => {
	const scope = readFileSync('../internal/notify/templates/msp_scope.html', 'utf8');
	expect([...scope.matchAll(/<p>(.*?)<\/p>/g)].map((p) => p[1].replace(/<[^>]*>/g, ''))).toEqual([
		m.support_access_msp_settings_note(),
		m.support_access_msp_can(),
		m.support_access_msp_not_see(),
		m.support_access_msp_cannot(),
		m.support_access_msp_daily()
	]);
});
