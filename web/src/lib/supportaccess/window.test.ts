import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { expect, test } from 'vitest';
import { SupportAccessRequestSchema } from '#lib/gen/werbot/v1/support_access_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { m } from '#lib/paraglide/messages.js';
import RequestWindow from './RequestWindow.svelte';

const request = (status: string, more: object = {}) =>
	create(SupportAccessRequestSchema, { id: `id-${status}`, status, requesterName: 'Sam Smith (sam)', reason: 'Investigate the failing deploy', ticket: 'SUP-42', role: Role.ADMIN, duration: { seconds: 3600n }, ...more });
const pending = request('pending');
const active = request('active');

const button = (body: string, label: string) => new RegExp(`<button[^>]*>(?:(?!</button>).)*>${label}<`).test(body);

const shownWindow = (r: ReturnType<typeof request>, canDecide = true) =>
	render(RequestWindow, { props: { request: r, canDecide, busy: false, onapprove: () => {}, ondeny: () => {}, onclose: () => {} } })
		.body.replace(/<!--.*?-->/g, '')
		.replaceAll('&quot;', '"');

test('the window of a pending request says who, why, how long and the whole text', () => {
	const body = shownWindow(pending);
	for (const s of ['Sam Smith', 'Investigate the failing deploy', 'SUP-42', 'Admin', '1h', m.support_access_settings_note(), m.support_access_can(), m.support_access_not_see(), m.support_access_cannot(), m.support_access_denial_note()]) {
		expect(body).toContain(s);
	}
	expect([button(body, 'Approve'), button(body, 'Deny')]).toEqual([true, true]);
	expect(button(shownWindow(pending, false), 'Approve')).toBe(false);
});

test('the window shows the login by itself, outside the box that the name scrolls in', () => {
	const row = (label: string, value: string) => new RegExp(`>${label}</span>(?:(?!miso-property__label).)*>${value}<`, 's');
	const body = shownWindow(request('pending', { requesterName: 'Ann Lee (ann)' }));
	expect(body).toMatch(row(m.requests_requester(), 'Ann Lee'));
	expect(body).toMatch(row(m.field_login(), 'ann'));
	expect(body).not.toContain('(ann)');
	expect(body).not.toMatch(/<span[^>]*tabindex="0"[^>]*>(?:(?!<\/span>).)*>ann</s);
	const nameless = shownWindow(request('pending', { requesterName: 'ann' }));
	expect(nameless).toMatch(row(m.field_login(), 'ann'));
	expect(nameless).not.toContain(`>${m.requests_requester()}<`);
});

test('the reason has its caption and keeps its line breaks, in a box that the keyboard can scroll', () => {
	const body = shownWindow(request('pending', { reason: 'first line\nsecond line' }));
	expect(body).toMatch(new RegExp(`>${m.requests_reason()}</span>\\s*<p[^>]*tabindex="0"[^>]*>first line\nsecond line</p>`));
});

test('text of the person is text, never markup', () => {
	const body = shownWindow(request('pending', { requesterName: '<img src=a>', reason: '<b>bold reason</b>', ticket: '<i>T-1</i>' }));
	for (const raw of ['<img src=a>', '<b>bold reason</b>', '<i>T-1</i>']) {
		expect(body).not.toContain(raw);
		expect(body).toContain(raw.replaceAll('<', '&lt;'));
	}
});

test('an emergency access has its mark in the window', () => {
	const mark = `>${m.support_access_emergency_mark()}<`;
	expect(shownWindow(request('active', { emergency: true }))).toContain(mark);
	expect(shownWindow(active)).not.toContain(mark);
});

test('an emergency access never shows a promise about recordings, and nothing is to decide', () => {
	const body = shownWindow(request('active', { emergency: true }));
	expect(body).toContain(m.support_access_can_emergency());
	expect(body).not.toContain('watch session recordings');
	expect(body).not.toContain(m.support_access_denial_note());
	expect([button(body, 'Approve'), button(body, 'Deny')]).toEqual([false, false]);
});

test('the window of an MSP names it, says what its admin gets, and never speaks of support', () => {
	const body = shownWindow(request('pending', { mspName: 'Northwind <IT>' }));
	const said = [m.support_access_msp_settings_note(), m.support_access_msp_can(), m.support_access_msp_not_see(), m.support_access_msp_cannot(), m.support_access_msp_daily(), m.support_access_msp_denial_note()];
	for (const s of ['Northwind &lt;IT>', 'Sam Smith', m.support_access_msp_window_title(), ...said]) expect(body).toContain(s);
	// "support" stays in the names of the classes only
	expect(body.replace(/<[^>]*>/g, ' ')).not.toMatch(/support/i);
	expect([button(body, 'Approve'), button(body, 'Deny')]).toEqual([true, true]);
	expect(shownWindow(request('active', { mspName: 'Northwind' }))).not.toContain(m.support_access_msp_denial_note());
	expect(shownWindow(pending)).not.toContain(m.support_access_msp_daily());
});
