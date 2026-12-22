import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { beforeEach, expect, test, vi } from 'vitest';
import { toasts } from '#lib/ui/index.js';
import { OrgStorageSchema, type OrgStorage } from '#lib/gen/werbot/v1/organization_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import Page from '../../routes/(app)/settings/organization/+page.svelte';
import { load } from '../../routes/(app)/settings/organization/+page';
import { StoragePage } from './storagePage.svelte.js';

const data = vi.hoisted(() => ({ session: { role: 0 }, features: { planLimits: {} as Record<string, bigint> } }));
const client = vi.hoisted(() => ({ getStorage: vi.fn(), setStorage: vi.fn(), deleteStorage: vi.fn() }));
// what the page under render starts with: a server render runs no onMount
const preset = vi.hoisted(() => ({ state: {} }));
vi.mock('$app/state', () => ({ page: { data } }));
vi.mock('$app/navigation', () => ({ invalidate: vi.fn() }));
vi.mock('#lib/api.js', () => ({ orgStorage: client }));
vi.mock('./storagePage.svelte.js', async (original) => {
	const real = await original<typeof import('./storagePage.svelte.js')>();
	return {
		StoragePage: class extends real.StoragePage {
			constructor() {
				super();
				Object.assign(this, preset.state);
			}
		}
	};
});

const saved = create(OrgStorageSchema, { endpoint: 'https://s3.example.test', bucket: 'recordings', prefix: 'werbot/', region: 'eu-west-1', accessKey: 'AKIA1' });
const submit = { preventDefault: () => {} };
const refused = (message: string, code = Code.InvalidArgument) => new ConnectError(message, code);
const answers = (storage: OrgStorage | undefined, recordingsLeft: bigint) => client.getStorage.mockResolvedValue({ storage, recordingsLeft });
const told = () => toasts.map((t) => t.text).join('\n');

async function opened(storage: OrgStorage | undefined = saved, left = 0n) {
	answers(storage, left);
	const model = new StoragePage();
	await model.load();
	return model;
}

beforeEach(() => {
	vi.resetAllMocks();
	toasts.length = 0;
	data.session.role = Role.OWNER;
	data.features.planLimits = {};
	preset.state = {};
	client.setStorage.mockResolvedValue({ storage: saved, recordingsLeft: 0n, testObjectLeft: false });
	client.deleteStorage.mockResolvedValue({ recordingsLeft: 0n });
});

test('a load fills the draft from the saved settings, without a secret', async () => {
	const model = await opened();
	expect(model.draft).toMatchObject({ endpoint: saved.endpoint, bucket: 'recordings', secretAccessKey: '' });
});

test('a change of the place asks with the count of the moment, and keeps the draft', async () => {
	const model = await opened();
	model.draft.bucket = 'other';
	model.draft.secretAccessKey = 's3cret';
	answers(saved, 2n);
	await model.submit(submit);
	expect(model.asking).toBe('change');
	expect(model.left).toBe(2n);
	expect(model.draft).toMatchObject({ bucket: 'other', secretAccessKey: 's3cret' });
	expect(client.setStorage).not.toHaveBeenCalled();
});

test('a change with no recordings and a change of another field are saved at once', async () => {
	const model = await opened();
	model.draft.region = 'eu-north-1';
	answers(saved, 2n);
	await model.submit(submit);
	expect(client.setStorage).toHaveBeenCalledOnce();
	answers(saved, 0n);
	model.draft.bucket = 'other';
	await model.submit(submit);
	expect(model.asking).toBe('');
	expect(client.setStorage).toHaveBeenCalledTimes(2);
});

test('without a count nothing is saved or removed', async () => {
	const model = await opened();
	model.draft.bucket = 'other';
	client.getStorage.mockRejectedValue(refused('down', Code.Unavailable));
	await model.submit(submit);
	await model.askRemove();
	expect(model.asking).toBe('');
	expect(model.busy).toBe(false);
	expect(client.setStorage).not.toHaveBeenCalled();
	expect(client.deleteStorage).not.toHaveBeenCalled();
	expect(toasts).not.toHaveLength(0);
});

test('a removal asks first, with the count of the moment', async () => {
	const model = await opened();
	answers(saved, 3n);
	await model.askRemove();
	expect(model.asking).toBe('remove');
	expect(model.left).toBe(3n);
	expect(client.deleteStorage).not.toHaveBeenCalled();
	await model.remove();
	expect(client.deleteStorage).toHaveBeenCalledOnce();
	expect(model.asking).toBe('');
});

test('an answer with a number the dialog did not name tells it', async () => {
	const model = await opened();
	client.setStorage.mockResolvedValue({ storage: saved, recordingsLeft: 5n });
	await model.save();
	expect(told()).toContain('5');
	toasts.length = 0;
	client.deleteStorage.mockResolvedValue({ recordingsLeft: 7n });
	answers(saved, 6n);
	await model.askRemove();
	await model.remove();
	expect(told()).toContain('7');
});

test('the number the dialog named is not told again', async () => {
	const model = await opened();
	model.draft.bucket = 'other';
	answers(saved, 5n);
	await model.submit(submit);
	client.setStorage.mockResolvedValue({ storage: saved, recordingsLeft: 5n });
	await model.save();
	expect(told()).not.toContain('5');
});

test('a saved secret leaves the page, also when the reload fails', async () => {
	const model = await opened();
	model.draft.secretAccessKey = 's3cret';
	client.getStorage.mockRejectedValue(refused('down', Code.Unavailable));
	await model.save();
	expect(client.setStorage.mock.calls[0][0]).toMatchObject({ secretAccessKey: 's3cret' });
	expect(model.draft.secretAccessKey).toBe('');
});

test('a refused setting stands at its field until the form changes, and the draft stays', async () => {
	const model = await opened();
	model.draft.bucket = 'B';
	model.draft.secretAccessKey = 's3cret';
	client.setStorage.mockRejectedValue(refused('bucket: must be lower case: invalid argument'));
	await model.save();
	expect(model.errors).toEqual({ bucket: 'Must be lower case' });
	expect(model.draft).toMatchObject({ bucket: 'B', secretAccessKey: 's3cret' });
	expect(model.busy).toBe(false);
	model.edited();
	expect(model.errors).toEqual({});
});

test('a failed check is a toast', async () => {
	const model = await opened();
	client.setStorage.mockRejectedValue(refused('storage check failed: get: AccessDenied: invalid argument'));
	await model.save();
	expect(model.errors).toEqual({});
	expect(told()).toContain('AccessDenied');
});

test('the fields are closed while a request runs', async () => {
	const model = await opened();
	const seen: boolean[] = [];
	const during = <T>(answer: T) => async () => (seen.push(model.busy), answer);
	client.getStorage.mockImplementation(during({ storage: saved, recordingsLeft: 0n }));
	client.setStorage.mockImplementation(during({ storage: saved, recordingsLeft: 0n, testObjectLeft: false }));
	model.draft.bucket = 'other';
	await model.submit(submit);
	expect(seen).toEqual([true, true, true]);
	expect(model.busy).toBe(false);
	const closed = /<fieldset[^>]* disabled/;
	expect(shown(Role.OWNER, undefined, { saved, busy: true }).body).toMatch(closed);
	expect(shown(Role.OWNER, undefined, { saved }).body).not.toMatch(closed);
});

test('a member is sent away', async () => {
	const open = (role: Role) => load({ parent: async () => ({ session: { role } }) } as never);
	await expect(open(Role.MEMBER)).rejects.toMatchObject({ status: 307, location: '/' });
	await expect(open(Role.OWNER)).resolves.toBeUndefined();
	await expect(open(Role.ADMIN)).resolves.toBeUndefined();
});

const shown = (role: Role, limit: bigint | undefined, state: object) => {
	data.session.role = role;
	data.features.planLimits = limit === undefined ? {} : { own_storage: limit };
	preset.state = { loaded: true, ...state };
	const body = render(Page).body;
	return {
		body,
		save: body.includes('Check and save'),
		remove: body.includes('Remove bucket'),
		form: body.includes('<form'),
		details: body.includes('miso-property'),
		notInPlan: body.includes('Your plan does not include'),
		ownerOnly: body.includes('Only an owner changes')
	};
};

test('the role and the limit decide what the page shows', () => {
	const full = { saved, draft: { ...saved, secretAccessKey: '' } };
	expect(shown(Role.OWNER, undefined, full)).toMatchObject({ save: true, remove: true, form: true, details: false, notInPlan: false, ownerOnly: false });
	expect(shown(Role.OWNER, undefined, {})).toMatchObject({ save: true, remove: false, form: true, details: false });
	expect(shown(Role.OWNER, 0n, full)).toMatchObject({ save: false, remove: true, form: false, details: true, notInPlan: true });
	expect(shown(Role.OWNER, 0n, {})).toMatchObject({ save: false, remove: false, form: false, details: false, notInPlan: true });
	expect(shown(Role.ADMIN, 1n, full)).toMatchObject({ save: false, remove: false, form: false, details: true, ownerOnly: true });
});

test('the page shows the field error, hides the secret and names the count in its dialogs', () => {
	const state = { saved, left: 4n, errors: { bucket: 'Must be lower case' } };
	const { body } = shown(Role.OWNER, undefined, state);
	expect(body).toContain('Must be lower case');
	expect(body).toMatch(/type="password"/);
	expect(body).toContain('Recordings in this bucket: 4');
	for (const asking of ['change', 'remove']) expect(shown(Role.OWNER, undefined, { ...state, asking }).body, asking).toContain('64 MiB');
	expect(shown(Role.OWNER, undefined, { ...state, left: 0n, asking: 'remove' }).body).not.toContain('64 MiB');
});
