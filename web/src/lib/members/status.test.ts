import { create } from '@bufbuild/protobuf';
import { timestampFromMs, timestampNow } from '@bufbuild/protobuf/wkt';
import { expect, test } from 'vitest';
import { GetSessionResponseSchema } from '#lib/gen/werbot/v1/auth_pb.js';
import { MemberSchema } from '#lib/gen/werbot/v1/member_pb.js';
import { fmt } from '#lib/format.js';
import { m } from '#lib/paraglide/messages.js';
import { memberStatus, supportUntil } from './status';

const disabled = (disabledReason: string) => memberStatus(create(MemberSchema, { disabledAt: timestampNow(), disabledReason }));

test('memberStatus', () => {
	expect(disabled('scim')).toEqual({ disabled: true, removing: false, reason: 'SCIM' });
	expect(disabled('ssf')).toEqual({ disabled: true, removing: false, reason: 'SSF' });
	expect(disabled('idp')).toEqual({ disabled: true, removing: false, reason: 'identity provider' });
	expect(disabled('other')).toEqual({ disabled: true, removing: false, reason: 'other' });
	expect(disabled('removed')).toMatchObject({ disabled: true, removing: true });
	expect(memberStatus(create(MemberSchema, {}))).toEqual({ disabled: false, removing: false, reason: '' });
	// a reason without disabled_at never marks the member disabled
	expect(memberStatus(create(MemberSchema, { disabledReason: 'removed' }))).toEqual({ disabled: false, removing: false, reason: '' });
});

test('a temporary membership of support says until when it lasts', () => {
	const expiresAt = timestampNow();
	expect(supportUntil(create(MemberSchema, { supportRequestId: 'r', expiresAt }))).toBe(m.members_support_until({ time: fmt(expiresAt) }));
	expect(supportUntil(create(MemberSchema, {}))).toBe('');
});

test('a temporary membership of an MSP is not called support', () => {
	const expiresAt = timestampNow();
	const member = create(MemberSchema, { supportRequestId: 'r', expiresAt });
	const time = fmt(expiresAt);
	const session = (parentId: string, ...supportAccess: { requestId: string; mspName: string }[]) => create(GetSessionResponseSchema, { organization: { parentId }, supportAccess });
	expect(supportUntil(member, session('p', { requestId: 'other', mspName: '' }, { requestId: 'r', mspName: 'Northwind' }))).toBe(m.members_msp_until({ time }));
	expect(supportUntil(member, session('p', { requestId: 'other', mspName: 'Northwind' }, { requestId: 'r', mspName: '' }))).toBe(m.members_support_until({ time }));
	// the session is older than the access, or the access is over: only without a parent it is support for sure
	expect(supportUntil(member, session('p', { requestId: 'other', mspName: '' }))).toBe(m.members_temporary_until({ time }));
	expect(supportUntil(member, session(''))).toBe(m.members_support_until({ time }));
});

test('a temporary membership of support that is over is not a disabled member: it says when it ended', () => {
	const [ended, expiresAt] = [timestampFromMs(Date.UTC(2026, 0, 2, 15)), timestampFromMs(Date.UTC(2026, 0, 2, 18))];
	const over = create(MemberSchema, { supportRequestId: 'r', expiresAt, disabledAt: ended, disabledReason: 'scim' });
	expect(memberStatus(over)).toEqual({ disabled: false, removing: false, reason: '' });
	expect(fmt(ended)).not.toBe(fmt(expiresAt));
	expect(supportUntil(over)).toBe(m.members_support_until({ time: fmt(ended) }));
});
