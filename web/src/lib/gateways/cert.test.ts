import { expect, test } from 'vitest';
import { CERT_WARN_DAYS, certExpiresSoon } from './cert';

const now = new Date('2026-11-15T00:00:00Z');

test('a certificate within 30 days of expiry is flagged', () => {
	expect(CERT_WARN_DAYS).toBe(30);
	expect(certExpiresSoon(new Date('2026-12-14T00:00:00Z'), now)).toBe(true);
	expect(certExpiresSoon(new Date('2026-12-15T00:00:00Z'), now)).toBe(true);
});

test('a certificate with more than 30 days left is not flagged', () => {
	expect(certExpiresSoon(new Date('2026-12-16T00:00:00Z'), now)).toBe(false);
});

test('an expired certificate is flagged', () => {
	expect(certExpiresSoon(new Date('2026-11-01T00:00:00Z'), now)).toBe(true);
});
