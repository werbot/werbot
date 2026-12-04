import { describe, expect, it } from 'vitest';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { tokenState } from './join-tokens.js';

const now = new Date('2026-12-04T12:00:00Z');
const at = (iso: string) => timestampFromDate(new Date(iso));

describe('tokenState', () => {
	it('is active while usable', () => {
		expect(tokenState({ expiresAt: at('2026-12-05T00:00:00Z'), uses: 1, maxUses: 2 }, now)).toBe('active');
		expect(tokenState({ uses: 9, maxUses: 0 }, now)).toBe('active');
	});
	it('names why a token no longer works, revoked first', () => {
		expect(tokenState({ revokedAt: at('2026-12-01T00:00:00Z'), expiresAt: at('2026-12-02T00:00:00Z'), uses: 2, maxUses: 2 }, now)).toBe('revoked');
		expect(tokenState({ expiresAt: at('2026-12-02T00:00:00Z'), uses: 2, maxUses: 2 }, now)).toBe('expired');
		expect(tokenState({ expiresAt: at('2026-12-05T00:00:00Z'), uses: 2, maxUses: 2 }, now)).toBe('used');
	});
});
