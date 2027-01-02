import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { render } from 'svelte/server';
import { expect, test, vi } from 'vitest';
import { fmtShort } from '#lib/format.js';
import { OrgExportSchema, type OrgExport } from '#lib/gen/werbot/v1/organization_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import Page from '../../routes/(app)/settings/organization/+page.svelte';
import ExportSection from './ExportSection.svelte';
import { ExportList } from './exportList.svelte.js';

const data = vi.hoisted(() => ({ session: { role: 0 }, features: { planLimits: {} } }));
// what the page under render starts with: a server render runs no onMount
const preset = vi.hoisted(() => ({ state: {} }));
vi.mock('$app/state', () => ({ page: { data } }));
vi.mock('$app/navigation', () => ({ invalidate: vi.fn() }));
vi.mock('#lib/api.js', () => ({ transport: {} }));
// the dialog of the storage section that is open
const opening = vi.hoisted(() => ({ asking: '' as '' | 'change' | 'remove' }));
vi.mock('./storagePage.svelte.js', async (original) => {
	const real = await original<typeof import('./storagePage.svelte.js')>();
	return {
		StoragePage: class extends real.StoragePage {
			constructor() {
				super();
				this.asking = opening.asking;
			}
		}
	};
});
vi.mock('./exportList.svelte.js', async (original) => {
	const real = await original<typeof import('./exportList.svelte.js')>();
	return {
		ExportList: class extends real.ExportList {
			constructor() {
				super();
				Object.assign(this, preset.state);
			}
		}
	};
});

const AT = timestampFromDate(new Date('2026-12-22T12:00:00Z'));
const make = (x: MessageInitShape<typeof OrgExportSchema> = {}) =>
	create(OrgExportSchema, { id: 'x1', status: 'ready', bytes: 2048n, createdAt: AT, requestedBy: 'u1', downloadUrl: '/api/exports/x1', ...x });

// the text of the section, without the marks of the render
const section = (...list: OrgExport[]) =>
	render(ExportSection, { props: { model: Object.assign(new ExportList(), { loaded: true, list, logins: { u1: 'ann' } }) } }).body.replace(/<!--.*?-->/g, '');

test('the section shows an export with its link, its size and who asked', () => {
	const body = section(make());
	expect(body).toMatch(/<a href="\/api\/exports\/x1" download/);
	expect(body).toContain('2.0 KiB');
	expect(body).toContain('by ann');
	expect(section(make({ requestedBy: '' }))).toContain('by a former member');
	for (const status of ['pending', 'running', 'failed', 'expired']) expect(section(make({ status })), status).not.toContain('<a ');
	expect(section()).toContain('No exports yet');
});

test('the section marks an export that is not complete, and it can be downloaded', () => {
	const body = section(make({ skippedRecordings: 7 }));
	expect(body).toContain('Not complete');
	expect(body).toContain('not in the archive: 7');
	expect(body).not.toContain('Ready');
	expect(body).toContain('/api/exports/x1');
	expect(section(make({ skippedRecordings: 0 }))).not.toContain('Not complete');
});

test('a replaced export has no link and no date until which it can be downloaded', () => {
	const until = timestampFromDate(new Date('2027-01-05T12:00:00Z'));
	const old = make({ id: 'x0', status: 'expired', downloadUrl: '', expiresAt: until, replacedBy: 'x1' });
	const body = section(make(), old);
	expect(body).toContain('Replaced by the export of');
	expect(body.match(/<a /g)).toHaveLength(1);
	expect(body).not.toContain('Expired');
	expect(body).not.toContain(fmtShort(until));
	expect(section(make({ status: 'expired', expiresAt: until }))).toContain(fmtShort(until));
});

test('the dialog warns that a new export can replace one that is ready, and only then', () => {
	const dialog = (...list: OrgExport[]) => render(ExportSection, { props: { model: Object.assign(new ExportList(), { asking: true, list }) } }).body;
	const text = 'it can replace the exports that you can download now. Download them first';
	expect(dialog(make())).toContain(text);
	for (const list of [[], [make({ status: 'expired' })], [make({ status: 'failed' })]]) expect(dialog(...list)).not.toContain(text);
});

test('the dialog says before the start what the archive has, lacks and allows', () => {
	const body = render(ExportSection, { props: { model: Object.assign(new ExportList(), { asking: true }) } }).body;
	for (const part of ['recordings of ended sessions', 'members, resources, policies and other data', 'no stored passwords, private keys or tokens, and no deleted data', 'cannot be read is left out', 'marked Not complete', 'secrets that people typed', 'for 7 days or until a newer one replaces it', 'One export a day; a failed one does not count']) expect(body).toContain(part);
});

const startButton = (state: object, role = Role.OWNER) => {
	data.session.role = role;
	preset.state = { loaded: true, ...state };
	const { body } = render(Page);
	return { section: body.includes('The data of the organization as a tar.gz file'), button: /<button[^>]*>(?:(?!<\/button>).)*Start export/s.exec(body)?.[0] };
};

test('the dialogs about the bucket warn of an export that can be downloaded', () => {
	data.session.role = Role.OWNER;
	const warned = (status: string) => {
		preset.state = { loaded: true, list: [make({ status })] };
		return (render(Page, { props: {} }).body.match(/An export that is stored in the bucket/g) ?? []).length;
	};
	opening.asking = 'remove';
	expect(warned('ready')).toBe(1);
	expect(warned('expired')).toBe(0);
	opening.asking = 'change';
	expect(warned('ready')).toBe(1);
	opening.asking = '';
	expect(warned('ready')).toBe(0);
});

test('only an owner sees the section and the button, which is closed until the next export is possible', () => {
	expect(startButton({}).section).toBe(true);
	expect(startButton({}).button).not.toMatch(/ disabled/);
	expect(startButton({ next: AT }).button).toMatch(/ disabled/);
	expect(startButton({ list: [make({ status: 'running' })] }).button).toMatch(/ disabled[^>]* title="An export is not finished yet|title="An export is not finished yet[^>]* disabled/);
	expect(startButton({ busy: true }).button).toMatch(/ disabled/);
	expect(startButton({ busy: true }).button).toContain('aria-busy="true"');
	expect(startButton({ loaded: false }).button).toBeUndefined();
	expect(startButton({ failed: true }).button).toBeUndefined();
	for (const role of [Role.ADMIN, Role.MEMBER]) expect(startButton({}, role)).toEqual({ section: false, button: undefined });
});
