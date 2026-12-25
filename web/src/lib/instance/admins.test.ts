import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { beforeEach, expect, test, vi } from 'vitest';
import { toasts } from '#lib/ui/index.js';
import { InstanceAdminSchema } from '#lib/gen/werbot/v1/instance_pb.js';
import { errorMessage } from '#lib/errors.js';
import { m } from '#lib/paraglide/messages.js';
import AdminsCard from './AdminsCard.svelte';
import { InstanceAdmins } from './admins.svelte.js';

const client = vi.hoisted(() => ({ listInstanceAdmins: vi.fn(), removeInstanceAdmin: vi.fn() }));
const nav = vi.hoisted(() => ({ goto: vi.fn(), invalidateAll: vi.fn() }));
vi.mock('$app/state', () => ({ page: { data: {} } }));
vi.mock('$app/navigation', () => nav);
vi.mock('#lib/api.js', () => ({ instance: client }));

const admin = (id: string, canManage = true, name = 'Sam Okafor') => create(InstanceAdminSchema, { id, name, login: `login-${id}`, email: `${id}@example.com`, canManage });
const told = () => toasts.map((t) => t.text).join('\n');
const refused = (text: string, code: Code) => new ConnectError(text, code);

// the model with the window open on one admin of two
async function asking() {
	const model = new InstanceAdmins();
	client.listInstanceAdmins.mockResolvedValue({ admins: [admin('me'), admin('them')], nextPage: 0 });
	await model.load();
	model.asking = model.list[1];
	client.listInstanceAdmins.mockClear();
	return model;
}

beforeEach(() => {
	vi.resetAllMocks();
	toasts.length = 0;
});

test('the list holds the admins of every page', async () => {
	client.listInstanceAdmins.mockResolvedValueOnce({ admins: [admin('a')], nextPage: 2 }).mockResolvedValueOnce({ admins: [admin('b')], nextPage: 0 });
	const model = new InstanceAdmins();
	await model.load();
	expect(model.list.map((a) => a.id)).toEqual(['a', 'b']);
	expect(client.listInstanceAdmins).toHaveBeenLastCalledWith({ page: 2, pageSize: 200 });
});

test('a list that cannot be read is a toast and a retry', async () => {
	client.listInstanceAdmins.mockRejectedValue(refused('instance admin required: permission denied', Code.PermissionDenied));
	const model = new InstanceAdmins();
	await model.load();
	expect(model.failed).toBe(true);
	expect(told()).toBe(m.error_instance_admin_required());
});

test('taking the right from another one closes the window and reads the list again', async () => {
	const model = await asking();
	client.removeInstanceAdmin.mockResolvedValue({});
	await model.remove('me');
	expect(client.removeInstanceAdmin).toHaveBeenCalledWith({ userId: 'them' });
	expect([model.asking, model.busy]).toEqual([undefined, false]);
	expect(client.listInstanceAdmins).toHaveBeenCalled();
	expect(told()).toContain('login-them');
	expect(nav.goto).not.toHaveBeenCalled();
});

test('taking it from oneself leaves the console with the session read anew', async () => {
	const model = await asking();
	client.removeInstanceAdmin.mockResolvedValue({});
	await model.remove('them');
	expect(nav.goto).toHaveBeenCalledWith('/', { invalidateAll: true });
	expect(client.listInstanceAdmins).not.toHaveBeenCalled();
	expect(told()).toBe(m.instance_admins_removed_self());
});

test.each([
	['last instance admin: another one must be able to manage the installation; that takes an enabled membership in an organization that is not being deleted, and there a sign-in with a password or a verified email domain: failed precondition', Code.FailedPrecondition, () => m.error_last_admin()],
	['the right has not been taken away, try again later: unavailable', Code.Unavailable, () => m.error_admin_not_removed()],
	// the step-up dialog was closed
	['mfa required', Code.PermissionDenied, () => m.error_mfa_required()]
])('a refusal that another try can follow keeps the window: %s', async (text, code, words) => {
	const model = await asking();
	client.removeInstanceAdmin.mockRejectedValue(refused(text, code));
	await model.remove('me');
	expect(told()).toBe(words());
	expect(model.asking?.id).toBe('them');
	expect([client.listInstanceAdmins.mock.calls.length, nav.invalidateAll.mock.calls.length, model.busy]).toEqual([0, 0, false]);
});

test('somebody who is no admin any more leaves the list', async () => {
	const model = await asking();
	client.removeInstanceAdmin.mockRejectedValue(refused('instance admin not found: not found', Code.NotFound));
	await model.remove('me');
	expect(told()).toBe(m.error_admin_gone({ login: 'login-them' }));
	expect(model.asking).toBeUndefined();
	expect(client.listInstanceAdmins).toHaveBeenCalled();
});

test.each([
	['taken away', {}],
	['gone', refused('instance admin not found: not found', Code.NotFound)]
])('the answer for one person leaves the window of another one alone: %s', async (_, outcome) => {
	const model = await asking();
	let answer!: () => void;
	client.removeInstanceAdmin.mockReturnValue(new Promise((yes, no) => (answer = () => (outcome instanceof Error ? no(outcome) : yes(outcome)))));
	const call = model.remove('me');
	// the window was closed and opened for another one while the server was at it
	model.asking = model.list[0];
	answer();
	await call;
	expect(model.asking?.id).toBe('me');
	expect(told()).toContain('login-them');
});

test('a 401 closes the window and leads to the sign-in', async () => {
	const model = await asking();
	client.removeInstanceAdmin.mockRejectedValue(refused('unauthenticated', Code.Unauthenticated));
	await model.remove('me');
	expect(model.asking).toBeUndefined();
	expect(told()).toBe(m.error_unauthenticated());
	expect(nav.goto.mock.calls).toEqual([['/login']]);
});

test('a retry that reads the list shows it again', async () => {
	client.listInstanceAdmins.mockRejectedValueOnce(refused('busy', Code.Unavailable)).mockResolvedValueOnce({ admins: [admin('a')], nextPage: 0 });
	const model = new InstanceAdmins();
	await model.load();
	await model.load();
	expect([model.failed, model.loaded, model.list.length]).toEqual([false, true, 1]);
});

test('the last admin is told that nothing has changed, wherever the words stand', () => {
	const text = 'last instance admin: another one must be able to manage the installation; that takes an enabled membership in an organization that is not being deleted, and there a sign-in with a password or a verified email domain: failed precondition';
	expect(errorMessage(refused(text, Code.FailedPrecondition))).toContain('nothing has changed');
});

test.each([
	['you are no longer an instance admin: permission denied', () => m.instance_admins_removed_self()],
	['instance admin required: permission denied', () => m.error_instance_admin_required()]
])('a caller without the right loses the console: %s', async (text, words) => {
	const model = await asking();
	client.removeInstanceAdmin.mockRejectedValue(refused(text, Code.PermissionDenied));
	await model.remove('me');
	expect(told()).toBe(words());
	expect(model.asking).toBeUndefined();
	expect(nav.invalidateAll).toHaveBeenCalled();
});

test('a row tells who it is, whether they can manage the installation and which one is the reader', () => {
	const model = new InstanceAdmins();
	model.list = [admin('me', true, 'Sam <b>Okafor</b>'), admin('them', false)];
	model.loaded = true;
	const { body } = render(AdminsCard, { props: { model, me: 'me' } });
	for (const text of ['login-me', 'me@example.com', 'login-them', 'them@example.com', m.instance_admins_can()]) expect(body).toContain(text);
	// the mark that needs attention is the red one
	expect(body).toMatch(new RegExp(`miso-badge--alert[^>]*>(<!--[^>]*-->)*${m.instance_admins_cannot()}<`));
	expect(body).toContain("only an owner's password counts");
	// the name is the person's own text
	expect(body).not.toContain('<b>');
	expect(body.split(`>${m.instance_admins_you()}<`)).toHaveLength(2);
	expect(body).toContain('https://docs.werbot.com/organizations/#make-a-user-an-instance-admin');
});

test('the window captions who it is about, and its button is off while the call runs', () => {
	const model = new InstanceAdmins();
	model.asking = admin('them', true, 'This right cannot be taken away');
	model.busy = true;
	const { body } = render(AdminsCard, { props: { model, me: 'me' } });
	for (const text of [m.field_name(), m.field_login(), m.field_email(), 'This right cannot be taken away', 'login-them', 'them@example.com']) expect(body).toContain(text);
	expect(body.match(/<button[^>]*disabled[^>]*>/g)).toHaveLength(1);
});
