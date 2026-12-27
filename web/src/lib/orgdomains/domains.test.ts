import { expect, test } from 'vitest';
import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import { OrgDomainSchema } from '#lib/gen/werbot/v1/organization_pb.js';
import { fmtDay } from '#lib/format.js';
import { m } from '#lib/paraglide/messages.js';
import { domainNeeded, domainStatus, txtRecord } from './domains.js';

const DAY = 86_400_000;
const at = (ms: number) => timestampFromMs(Date.UTC(2026, 11, 1, 12) + ms);

test('txt instructions', () => {
	const d = create(OrgDomainSchema, { domain: 'example.test', token: 'tok_123' });
	expect(txtRecord(d)).toEqual({ name: '_werbot-challenge.example.test', value: 'werbot-verify=tok_123' });
});

test('domain status', () => {
	// never verified: waits for the record, whatever the checks found
	const pending = domainStatus(create(OrgDomainSchema, { domain: 'a.test', checkedAt: at(0), missingSince: at(0) }));
	expect(pending).toEqual({ tone: 'upcoming', label: m.domains_status_pending(), detail: m.domains_pending_hint() });

	// verified and found: when it was last checked
	const verified = domainStatus(create(OrgDomainSchema, { domain: 'a.test', verifiedAt: at(-DAY), checkedAt: at(0) }));
	expect(verified).toEqual({ tone: 'accent', label: m.domains_status_verified(), detail: m.domains_checked({ day: fmtDay(at(0)) }) });

	// verified, never checked since
	const fresh = domainStatus(create(OrgDomainSchema, { domain: 'a.test', verifiedAt: at(0) }));
	expect(fresh.detail).toBe(m.domains_checked({ day: fmtDay(at(0)) }));

	// verified, the record is gone: the verification ends 7 days after the first miss
	const missing = domainStatus(create(OrgDomainSchema, { domain: 'a.test', verifiedAt: at(-9 * DAY), checkedAt: at(0), missingSince: at(-DAY) }));
	expect(missing).toEqual({
		tone: 'alert',
		label: m.domains_status_missing(),
		detail: m.domains_missing_since({ since: fmtDay(at(-DAY)), until: fmtDay(at(6 * DAY)) })
	});
});

test('domainNeeded asks only in a cloud, where the plan has a name', async () => {
	let asked = 0;
	const list = (...domains: MessageInitShape<typeof OrgDomainSchema>[]) => async () => (asked++, { domains: domains.map((d) => create(OrgDomainSchema, d)) });
	expect(await domainNeeded('free', list())).toBe(true);
	expect(await domainNeeded('free', list({ domain: 'waits.example' }))).toBe(true);
	expect(await domainNeeded('free', list({ domain: 'waits.example' }, { verifiedAt: at(0) }))).toBe(false);
	// the record is missing, the verification has not ended yet
	expect(await domainNeeded('free', list({ verifiedAt: at(-DAY), missingSince: at(0) }))).toBe(false);
	expect(asked).toBe(4);
	// an installation of its own, also with the cloud module but without its license
	expect(await domainNeeded('', list())).toBe(false);
	expect(await domainNeeded(undefined, list())).toBe(false);
	expect(asked).toBe(4);
});
