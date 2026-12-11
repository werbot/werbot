import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { expect, test } from 'vitest';
import { OrgCASchema } from '#lib/gen/werbot/v1/ca_pb.js';
import { caText, certExpiresSoon, enrollCommand, joinTokenRequest, labelsValid, rotationNeedsForce, targetCaKeys } from './hosts';

const DAY = 86_400_000;
const now = new Date('2026-11-30T12:00:00Z');
const at = (ms: number) => new Date(now.getTime() + ms);

test('enroll command reads the token from stdin', () => {
	expect(enrollCommand('https://w.example')).toBe('sudo werbot host enroll --server https://w.example --token-file -');
});

test('certificate expires soon under 7 days', () => {
	expect(certExpiresSoon(at(6 * DAY), now)).toBe(true);
	expect(certExpiresSoon(at(8 * DAY), now)).toBe(false);
	expect(certExpiresSoon(at(-DAY), now)).toBe(true);
});

test('finish needs force only with pending hosts inside the 72 h grace', () => {
	const ca = (pending: number, startedMs?: number) =>
		create(OrgCASchema, { hostsPending: pending, rotationStartedAt: startedMs === undefined ? undefined : timestampFromDate(at(startedMs)) });
	expect(rotationNeedsForce(ca(2, -DAY), now)).toBe(true);
	expect(rotationNeedsForce(ca(0, -DAY), now)).toBe(false);
	expect(rotationNeedsForce(ca(2, -4 * DAY), now)).toBe(false);
	expect(rotationNeedsForce(ca(2), now)).toBe(false);
});

test('finish needs force per purpose until the previous key can no longer be in use', () => {
	const started = new Date('2027-01-01T00:00:00Z');
	const ca = (purpose: string, rotationState: string, hostsPending = 0) =>
		create(OrgCASchema, { purpose, rotationState, hostsPending, rotationStartedAt: timestampFromDate(started) });
	const t = (iso: string) => new Date(iso);
	expect(rotationNeedsForce(ca('user', 'standby'), t('2027-01-01T00:30:00Z'))).toBe(false);
	expect(rotationNeedsForce(ca('user', 'rotating'), t('2027-01-01T01:00:59Z'))).toBe(true);
	expect(rotationNeedsForce(ca('user', 'rotating'), t('2027-01-01T01:01:00Z'))).toBe(false);
	expect(rotationNeedsForce(ca('oauth', 'rotating'), t('2027-01-01T00:15:59Z'))).toBe(true);
	expect(rotationNeedsForce(ca('oauth', 'rotating'), t('2027-01-01T00:16:00Z'))).toBe(false);
	expect(rotationNeedsForce(ca('host', 'rotating', 2), t('2027-01-03T23:59:59Z'))).toBe(true);
	expect(rotationNeedsForce(ca('host', 'rotating', 2), t('2027-01-04T00:00:00Z'))).toBe(false);
	expect(rotationNeedsForce(ca('host', 'rotating', 0), t('2027-01-01T00:01:00Z'))).toBe(false);
	expect(rotationNeedsForce(ca('target', 'rotating', 1), t('2027-01-02T00:00:00Z'))).toBe(true);
});

test('CA texts follow the purpose; an unknown purpose reads as the host CA', () => {
	expect(caText('user').name()).toBe('User CA');
	expect(caText('oauth').name()).toBe('OAuth signing key');
	expect(caText('target').force(3)).toContain('3 hosts');
	expect(caText('other').name()).toBe('Host CA');
});

test('labels need key=value pairs', () => {
	expect(labelsValid('')).toBe(true);
	expect(labelsValid('env=prod, team=a')).toBe(true);
	expect(labelsValid('env=prod, ')).toBe(true);
	expect(labelsValid('env=prod, team')).toBe(false);
	expect(labelsValid('=prod')).toBe(false);
});

test('join token request never sends a zero duration', () => {
	const r = joinTokenRequest({ name: ' ci ', labels: 'env=prod, team=a', hours: '', maxUses: '' });
	expect(r).toEqual({ name: 'ci', labels: { env: 'prod', team: 'a' }, expiresIn: undefined, maxUses: 0 });
	expect(joinTokenRequest({ name: 'ci', labels: '', hours: '0', maxUses: '5' }).expiresIn).toBeUndefined();
	const d = joinTokenRequest({ name: 'ci', labels: '', hours: '48', maxUses: '5' });
	expect(Number(d.expiresIn?.seconds)).toBe(48 * 3600);
	expect(d.maxUses).toBe(5);
});

test('target CA hint adds the next key only while the target CA rotates', () => {
	const ca = (purpose: string, rotationState: string, nextPublicKey = '') =>
		create(OrgCASchema, { purpose, rotationState, publicKey: `${purpose}-cur`, nextPublicKey });
	expect(targetCaKeys([ca('host', 'rotating', 'host-next'), ca('target', 'standby')])).toEqual({ current: 'target-cur', next: '' });
	expect(targetCaKeys([ca('target', 'rotating', 'target-next')])).toEqual({ current: 'target-cur', next: 'target-next' });
	expect(targetCaKeys([ca('host', 'rotating', 'host-next')])).toEqual({ current: '', next: '' });
});
