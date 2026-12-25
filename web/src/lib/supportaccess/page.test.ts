import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { beforeEach, expect, test, vi } from 'vitest';
import { toasts } from '#lib/ui/index.js';
import { SupportAccessRequestSchema } from '#lib/gen/werbot/v1/support_access_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { m } from '#lib/paraglide/messages.js';
import Page from '../../routes/(app)/settings/support-access/+page.svelte';
import RequestWindow from './RequestWindow.svelte';
import { SupportAccessPage } from './page.svelte.js';

const data = vi.hoisted(() => ({ session: { role: 0, organizationState: 'active' }, features: { planState: 'active' } }));
const url = vi.hoisted(() => ({ search: '' }));
const client = vi.hoisted(() => ({ listRequests: vi.fn(), approveRequest: vi.fn(), denyRequest: vi.fn(), revokeAccess: vi.fn(), getSettings: vi.fn(), updateSettings: vi.fn() }));
const nav = vi.hoisted(() => ({ invalidateAll: vi.fn(), goto: vi.fn() }));
// what the page under render starts with: a server render runs no onMount
const preset = vi.hoisted(() => ({ state: {} }));
vi.mock('$app/state', () => ({
	page: {
		data,
		get url() {
			return new URL('http://w.test/settings/support-access' + url.search);
		}
	}
}));
vi.mock('$app/navigation', () => nav);
vi.mock('#lib/api.js', () => ({ supportAccess: client, settings: client }));
vi.mock('./page.svelte.js', async (original) => {
	const real = await original<typeof import('./page.svelte.js')>();
	return {
		SupportAccessPage: class extends real.SupportAccessPage {
			constructor() {
				super();
				Object.assign(this, preset.state);
			}
		}
	};
});

const request = (status: string, more: object = {}) =>
	create(SupportAccessRequestSchema, { id: `id-${status}`, status, requesterName: 'Sam Smith (sam)', reason: 'Investigate the failing deploy', ticket: 'SUP-42', role: Role.ADMIN, duration: { seconds: 3600n }, ...more });
const pending = request('pending');
const active = request('active');
const told = () => toasts.map((t) => t.text).join('\n');
const listed = (...requests: ReturnType<typeof request>[]) => client.listRequests.mockResolvedValue({ requests });

async function opened(...requests: ReturnType<typeof request>[]) {
	listed(...requests);
	const model = new SupportAccessPage();
	await model.load();
	return model;
}

beforeEach(() => {
	vi.resetAllMocks();
	toasts.length = 0;
	url.search = '';
	preset.state = {};
	data.session = { role: Role.OWNER, organizationState: 'active' };
	data.features.planState = 'active';
	client.getSettings.mockResolvedValue({ settings: { supportEmergencyAccess: 'allowed' } });
});

test('the access is asked for only by the button in the window', async () => {
	const model = await opened(pending);
	model.open(pending);
	expect(model.shown).toBe(pending);
	expect(client.approveRequest).not.toHaveBeenCalled();
	client.approveRequest.mockResolvedValue({});
	listed(active);
	await model.approve();
	expect(client.approveRequest).toHaveBeenCalledWith({ id: 'id-pending' });
	expect(model.shown).toBeUndefined();
	expect(model.requests).toEqual([active]);
	// the banner is the layout's session
	expect(nav.invalidateAll).toHaveBeenCalled();
	expect(told()).toBe(m.support_access_approved());
});

test('a member asks the server for nothing', async () => {
	data.session.role = Role.MEMBER;
	await opened(pending);
	expect(client.listRequests).not.toHaveBeenCalled();
	expect(client.getSettings).not.toHaveBeenCalled();
});

test('a request that somebody else decided meanwhile shows the refusal and the fresh state', async () => {
	const model = await opened(pending);
	model.open(pending);
	client.denyRequest.mockRejectedValue(new ConnectError('request is not pending: failed precondition', Code.FailedPrecondition));
	const gone = request('denied', { id: pending.id });
	listed(gone);
	await model.deny();
	expect(told()).toBe(m.error_request_not_pending());
	expect(model.requests).toEqual([gone]);
	expect(model.shown).toBe(gone);
	expect(nav.invalidateAll).toHaveBeenCalled();
});

test('a revoke waits for its confirmation and loads the lists again', async () => {
	const model = await opened(active);
	model.revoking = active;
	expect(client.revokeAccess).not.toHaveBeenCalled();
	client.revokeAccess.mockResolvedValue({});
	listed(request('revoked'));
	await model.revoke();
	expect(client.revokeAccess).toHaveBeenCalledWith({ id: 'id-active' });
	expect(model.revoking).toBeUndefined();
	expect(model.requests.map((r) => r.status)).toEqual(['revoked']);
	// an access that is over already closes the question; one that could not be ended keeps it
	model.revoking = active;
	client.revokeAccess.mockRejectedValue(new ConnectError('access is not active: failed precondition', Code.FailedPrecondition));
	await model.revoke();
	expect(model.revoking).toBeUndefined();
	listed(active);
	await model.load();
	model.revoking = active;
	client.revokeAccess.mockRejectedValue(new ConnectError('busy, try again later', Code.Unavailable));
	await model.revoke();
	expect(model.revoking?.id).toBe(active.id);
});

test('the emergency setting: saved by the button, with only its field', async () => {
	client.getSettings.mockResolvedValue({ settings: {} });
	const model = await opened();
	expect([model.saved, model.emergency]).toEqual(['allowed', 'allowed']);
	model.emergency = 'disabled';
	client.updateSettings.mockResolvedValue({ settings: { supportEmergencyAccess: 'disabled' } });
	await model.saveEmergency({ preventDefault: () => {} });
	expect(client.updateSettings).toHaveBeenCalledWith({ settings: { supportEmergencyAccess: 'disabled' }, updateMask: { paths: ['support_emergency_access'] } });
	expect(model.saved).toBe('disabled');
});

const html = (state: object) => {
	preset.state = { loaded: true, ...state };
	return render(Page, { props: {} }).body.replace(/<!--.*?-->/g, '');
};
const button = (body: string, label: string) => new RegExp(`<button[^>]*>(?:(?!</button>).)*>${label}<`).test(body);

test('an owner gets the buttons, an admin only reads, a member gets a note', () => {
	const owner = html({ requests: [pending] });
	expect(owner).toContain('Sam Smith (sam)');
	expect([button(owner, 'Approve'), button(owner, 'Deny'), button(owner, 'Save')]).toEqual([true, true, true]);
	data.session.role = Role.ADMIN;
	const admin = html({ requests: [pending] });
	expect(admin).toContain('Sam Smith (sam)');
	expect(admin).toContain(m.support_access_emergency_allowed());
	expect([button(admin, 'Approve'), button(admin, 'Deny'), button(admin, 'Save')]).toEqual([false, false, false]);
	data.session.role = Role.MEMBER;
	const member = html({ requests: [pending] });
	expect(member).toContain(m.support_access_admins_only());
	expect(member).not.toContain('Sam Smith');
});

test('an owner sets the emergency access also while the organization is suspended or the plan is frozen', () => {
	const switches = (body: string) => /<fieldset[^>]*>/.exec(body)![0];
	for (const [organizationState, planState] of [['suspended', 'active'], ['active', 'frozen']]) {
		data.session = { role: Role.OWNER, organizationState };
		data.features.planState = planState;
		const owner = html({ saved: 'allowed', emergency: 'disabled' });
		expect(switches(owner)).not.toContain('disabled');
		expect(owner).toMatch(new RegExp(`<button(?![^>]*\\bdisabled\\b)[^>]*>(?:(?!</button>).)*>${m.settings_save()}<`));
		data.session.role = Role.ADMIN;
		expect(switches(html({}))).toContain('disabled');
	}
});

test('a request that is over has no button', () => {
	for (const status of ['ended', 'expired', 'revoked', 'denied']) {
		url.search = '?tab=history';
		const body = html({ requests: [request(status)] });
		expect(body).toContain('Sam Smith (sam)');
		expect([m.support_access_approve(), m.support_access_deny(), m.support_access_revoke()].map((label) => button(body, label))).toEqual([false, false, false]);
	}
});

test('the tabs of the lists, and the one the email link points into', () => {
	const requests = [pending, request('active', { requesterName: 'Act' }), request('ended', { requesterName: 'Old', mailFailed: true })];
	expect(html({ requests })).not.toContain('>Old<');
	url.search = '?tab=history';
	const history = html({ requests });
	expect(history).toContain('>Old<');
	expect(history).toContain(m.support_access_mail_failed());
	url.search = '?id=id-active';
	const linked = html({ requests });
	expect(linked).toContain('>Act<');
	expect(linked).toMatch(/<tr[^>]*aria-selected="true"/);
	url.search = '';
	expect(html({ requests: [] })).toContain(m.support_access_empty());
});

// the width that cuts is CSS, which no server render measures: these hold what a cut leaves in reach
test('a row of the list has the login by itself and the full name and address at hand', () => {
	const body = html({ requests: [request('pending', { requesterName: 'Ann Lee (ann)', requesterEmail: 'ann@example.test' })] });
	expect(body).toMatch(/<button class="row-name[^"]*" title="Ann Lee \(ann\)"><bdi>Ann Lee<\/bdi><\/button>/);
	expect(body).toMatch(/<bdi class="login[^"]*">ann<\/bdi>/);
	expect(body).toMatch(/<span class="email[^"]*" title="ann@example.test">ann@example.test<\/span>/);
	// without a name the login is the title of the row, and that title wraps
	const nameless = html({ requests: [request('pending', { requesterName: 'ann' })] });
	expect(nameless).toMatch(/<button class="row-name[^"]*\blogin\b[^"]*" title="ann"><bdi>ann<\/bdi><\/button>/);
	expect(nameless).not.toMatch(/<bdi class="login/);
});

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

test('an answer that comes late does not put its request into the window of another', async () => {
	const other = request('pending', { id: 'other' });
	const model = await opened(pending, other);
	for (const refused of [true, false]) {
		model.open(pending);
		let answer!: () => void;
		client.approveRequest.mockReturnValue(new Promise((ok, fail) => (answer = () => (refused ? fail(new ConnectError('request is not pending', Code.FailedPrecondition)) : ok({})))));
		const call = model.approve();
		// closed with Escape and opened again from the row of another request
		model.shown = undefined;
		model.open(other);
		answer();
		await call;
		expect(model.shown).toBe(other);
	}
	const second = request('active', { id: 'second' });
	model.revoking = active;
	let answer!: () => void;
	client.revokeAccess.mockReturnValue(new Promise<object>((ok) => (answer = () => ok({}))));
	const call = model.revoke();
	model.revoking = second;
	answer();
	await call;
	expect(model.revoking).toBe(second);
});

test('an emergency access never shows a promise about recordings, and nothing is to decide', () => {
	const body = shownWindow(request('active', { emergency: true }));
	expect(body).toContain(m.support_access_can_emergency());
	expect(body).not.toContain('watch session recordings');
	expect(body).not.toContain(m.support_access_denial_note());
	expect([button(body, 'Approve'), button(body, 'Deny')]).toEqual([false, false]);
});
