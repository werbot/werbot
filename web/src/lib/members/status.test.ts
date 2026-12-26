import { create } from '@bufbuild/protobuf';
import { timestampNow } from '@bufbuild/protobuf/wkt';
import { expect, test } from 'vitest';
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
