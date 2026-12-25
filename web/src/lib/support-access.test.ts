import { create } from '@bufbuild/protobuf';
import { expect, test, vi } from 'vitest';
import { GetSessionResponseSchema } from '#lib/gen/werbot/v1/auth_pb.js';
import { inSupport } from './support-access.js';

test('a session of support is one whose own request is among the accesses that go on', async () => {
	const s = create(GetSessionResponseSchema, { instanceAdmin: true, supportAccess: [{ requestId: 'r1' }, { requestId: 'r2' }] });
	const mine = (...ids: string[]) => vi.fn().mockResolvedValue({ requests: ids.map((id) => ({ id })) });
	expect(await inSupport(s, mine('r2'))).toBe(true);
	expect(await inSupport(s, mine('other'))).toBe(false);
	expect(await inSupport(s, mine())).toBe(false);
	// what cannot be read hides more
	expect(await inSupport(s, vi.fn().mockRejectedValue(new Error('down')))).toBe(true);
	// nobody else asks: without an access, or without the right of an instance admin
	const list = mine('r1');
	expect(await inSupport(create(GetSessionResponseSchema, { instanceAdmin: true }), list)).toBe(false);
	expect(await inSupport(create(GetSessionResponseSchema, { supportAccess: [{ requestId: 'r1' }] }), list)).toBe(false);
	expect(list).not.toHaveBeenCalled();
});
