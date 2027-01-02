import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { beforeEach, expect, test, vi } from 'vitest';
import { SupportAccessRequestSchema } from '#lib/gen/werbot/v1/support_access_pb.js';
import { m } from '#lib/paraglide/messages.js';
import Page from '../../routes/(app)/instance/support-access/+page.svelte';

const url = vi.hoisted(() => ({ search: '' }));
// what the page under render starts with: a server render runs no onMount
const preset = vi.hoisted(() => ({ state: {} }));
vi.mock('$app/state', () => ({
	page: {
		data: {},
		get url() {
			return new URL('http://w.test/instance/support-access' + url.search);
		}
	}
}));
vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('#lib/api.js', () => ({ supportAccess: {}, instance: {}, auth: {}, transport: {} }));
vi.mock('./mine.svelte.js', async (original) => {
	const real = await original<typeof import('./mine.svelte.js')>();
	return {
		...real,
		MyRequests: class extends real.MyRequests {
			constructor() {
				super();
				Object.assign(this, preset.state);
			}
		}
	};
});

const request = (status: string) =>
	create(SupportAccessRequestSchema, { id: `id-${status}`, status, orgId: `org-${status}`, orgName: 'Initech', reason: '<img src=x onerror=alert(1)>', duration: { seconds: 3600n } });
const page = (tab: string, ...statuses: string[]) => {
	url.search = `?tab=${tab}`;
	preset.state = { loaded: true, requests: statuses.map(request) };
	return render(Page).body;
};

beforeEach(() => {
	preset.state = {};
});

test('the page is about the caller and says so', () => {
	const body = page('pending');
	expect(body).toContain(m.support_access_mine());
	expect(body).toContain(m.support_access_none_mine());
});

test('a row names the organization and its id, and shows the reason as text', () => {
	const body = page('pending', 'pending');
	expect(body).toContain('Initech');
	expect(body).toContain('org-pending');
	expect(body).not.toContain('<img src=x');
	expect(body).toContain('&lt;img src=x');
});

test('only a request that is still open can be withdrawn or ended', () => {
	expect(page('pending', 'pending')).toContain(m.support_access_withdraw());
	const history = page('history', 'denied', 'expired', 'ended', 'revoked');
	expect(history).toContain('org-revoked');
	expect(history).not.toContain(m.support_access_withdraw());
	expect(history).not.toContain(m.support_access_end());
});
