import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { beforeEach, expect, test, vi } from 'vitest';
import { toasts } from '#lib/ui/index.js';
import { SupportAccessRequestSchema } from '#lib/gen/werbot/v1/support_access_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { m } from '#lib/paraglide/messages.js';
import Page from '../../routes/(app)/settings/support-access/+page.svelte';
import { SupportAccessPage } from './page.svelte.js';

const data = vi.hoisted(() => ({ session: { role: 0, organizationState: 'active', organization: { parentId: '' } }, features: { planState: 'active' } }));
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
vi.mock('#lib/api.js', () => ({ supportAccess: client, settings: client, transport: {} }));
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
	data.session = { role: Role.OWNER, organizationState: 'active', organization: { parentId: '' } };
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

test('the settings: saved by the button, with only what was changed', async () => {
	client.getSettings.mockResolvedValue({ settings: {} });
	const model = await opened();
	expect([model.saved, model.chosen]).toEqual([{ emergency: 'allowed', msp: 'approval' }, { emergency: 'allowed', msp: 'approval' }]);
	expect(model.changed).toBe(false);
	const saves = async (settings: object, paths: string[], answer: object) => {
		expect(model.changed).toBe(true);
		client.updateSettings.mockResolvedValue({ settings: answer });
		await model.save({ preventDefault: () => {} });
		expect(client.updateSettings).toHaveBeenLastCalledWith({ settings, updateMask: { paths } });
		expect(model.changed).toBe(false);
	};
	model.chosen.emergency = 'disabled';
	await saves({ supportEmergencyAccess: 'disabled' }, ['support_emergency_access'], { supportEmergencyAccess: 'disabled', mspAccess: 'approval' });
	model.chosen.msp = 'standing';
	await saves({ mspAccess: 'standing' }, ['msp_access'], { supportEmergencyAccess: 'disabled', mspAccess: 'standing' });
	model.chosen = { emergency: 'allowed', msp: 'approval' };
	await saves({ supportEmergencyAccess: 'allowed', mspAccess: 'approval' }, ['support_emergency_access', 'msp_access'], {});
	expect(model.saved).toEqual({ emergency: 'allowed', msp: 'approval' });
	model.chosen.msp = 'standing';
	client.updateSettings.mockRejectedValue(new ConnectError('owner role required: permission denied', Code.PermissionDenied));
	await model.save({ preventDefault: () => {} });
	expect(told()).toContain(m.error_permission_denied());
	expect([model.saved.msp, model.chosen.msp]).toEqual(['approval', 'standing']);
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

test('an owner sets the emergency and the MSP access also while the organization is suspended or the plan is frozen', () => {
	const switches = (body: string) => {
		const found = body.match(/<fieldset[^>]*>/g)!;
		expect(found).toHaveLength(2);
		return found;
	};
	for (const [organizationState, planState] of [['suspended', 'active'], ['active', 'frozen']]) {
		data.session = { role: Role.OWNER, organizationState, organization: { parentId: 'p' } };
		data.features.planState = planState;
		const owner = html({ chosen: { emergency: 'disabled', msp: 'approval' } });
		expect(switches(owner).join()).not.toContain('disabled');
		expect(owner).toMatch(new RegExp(`<button(?![^>]*\\bdisabled\\b)[^>]*>(?:(?!</button>).)*>${m.settings_save()}<`));
		data.session.role = Role.ADMIN;
		for (const s of switches(html({}))) expect(s).toContain('disabled');
	}
});

test('the MSP access stands only in an organization with a parent, and says what an entry is', () => {
	expect(html({})).not.toContain(m.support_access_msp_setting());
	data.session.organization.parentId = 'p';
	const child = html({});
	for (const s of [
		m.support_access_msp_setting(),
		m.support_access_msp_intro(),
		m.support_access_msp_approval_hint(),
		m.support_access_msp_standing_hint(),
		m.support_access_msp_scope(),
		m.support_access_msp_trace(),
		m.support_access_msp_daily()
	]) {
		expect(child).toContain(s);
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

test('what an owner decided about an MSP is not told as support', async () => {
	const mine = { mspName: 'Northwind' };
	const model = await opened(request('pending', mine), request('active', mine));
	for (const call of [client.approveRequest, client.denyRequest, client.revokeAccess]) call.mockResolvedValue({});
	model.open(model.requests[0]);
	await model.approve();
	expect(toasts.at(-1)!.text).toBe(m.support_access_msp_approved());
	model.open(model.requests[0]);
	await model.deny();
	expect(toasts.at(-1)!.text).toBe(m.support_access_msp_denied());
	model.revoking = model.requests[1];
	await model.revoke();
	expect(toasts.at(-1)!.text).toBe(m.support_access_msp_revoked());
});

test('a request of an MSP names it in the list', () => {
	expect(html({ requests: [request('pending', { mspName: 'Northwind <IT>' })] })).toContain('Northwind &lt;IT>');
	expect(html({ requests: [pending] })).not.toContain(`${m.support_access_msp()}:`);
});

test('the question before a revoke says what follows for an MSP with standing access', () => {
	const asked = (r: ReturnType<typeof request>, msp: string) => html({ revoking: r, saved: { emergency: 'allowed', msp } });
	const mine = request('active', { mspName: 'Northwind' });
	const standing = asked(mine, 'standing');
	for (const s of [m.support_access_msp_revoke_title(), m.support_access_msp_revoke_confirm(), m.support_access_msp_revoke_standing()]) expect(standing).toContain(s);
	expect(standing).not.toContain(m.support_access_revoke_confirm());
	expect(asked(mine, 'approval')).not.toContain(m.support_access_msp_revoke_standing());
	const support = asked(active, 'standing');
	expect(support).toContain(m.support_access_revoke_confirm());
	expect(support).not.toContain(m.support_access_msp_revoke_standing());
});
