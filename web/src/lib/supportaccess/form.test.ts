import { beforeEach, expect, test, vi } from 'vitest';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { RequestDraft } from './form.svelte.js';

const send = vi.fn();
const reason = 'Investigate the failing deploy';
const filled = () => Object.assign(new RequestDraft(), { orgId: 'customer', reason, ticket: ' SUP-42 ' });
const emergency = (draft: RequestDraft) => {
	draft.emergency = true;
	draft.cap();
	return draft;
};

beforeEach(() => {
	vi.resetAllMocks();
	send.mockResolvedValue({ status: 'pending' });
});

test('an emergency access is offered for an hour at most', () => {
	const draft = filled();
	draft.duration = '240';
	expect(draft.durations.map((d) => d.value)).toEqual(['15', '30', '60', '120', '240']);
	emergency(draft);
	expect(draft.duration).toBe('60');
	expect(draft.durations.map((d) => d.value)).toEqual(['15', '30', '60']);
});

test('what is sent is what the form holds, and after it the form is empty and calm', async () => {
	const draft = emergency(filled());
	await draft.submit(send);
	expect(send).toHaveBeenCalledWith({ orgId: 'customer', reason, ticket: 'SUP-42', role: Role.MEMBER, duration: expect.objectContaining({ seconds: 3600n }), emergency: true });
	expect([draft.orgId, draft.reason, draft.ticket, draft.emergency]).toEqual(['', '', '', false]);
});

test('a refused request keeps the texts; the form that opens again is never an emergency', async () => {
	const draft = emergency(filled());
	send.mockResolvedValue(undefined);
	await draft.submit(send);
	expect([draft.orgId, draft.reason, draft.emergency]).toEqual(['customer', reason, true]);
	// what the window does on open and on another organization
	draft.calm();
	expect(draft.emergency).toBe(false);
});

test('the reason is counted as the server counts it, before anything is sent', async () => {
	const draft = filled();
	// ten UTF-16 units, five characters; and nine characters between spaces
	for (const short of ['\u{1F525}'.repeat(5), '   ninechars   ']) {
		draft.reason = short;
		await draft.submit(send);
		expect(draft.short).toBe(true);
	}
	expect(send).not.toHaveBeenCalled();
	draft.reason = '\u{1F525}'.repeat(10);
	await draft.submit(send);
	expect(send).toHaveBeenCalledOnce();
});
