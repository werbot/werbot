import { timestampDate, type Timestamp } from '@bufbuild/protobuf/wkt';

/** A join token is active until it is revoked, expires or registers max_uses hosts (0: no limit). */
export type TokenState = 'active' | 'revoked' | 'expired' | 'used';

type Token = { revokedAt?: Timestamp; expiresAt?: Timestamp; uses: number; maxUses: number };

export function tokenState(t: Token, now = new Date()): TokenState {
	if (t.revokedAt) return 'revoked';
	if (t.expiresAt && timestampDate(t.expiresAt) < now) return 'expired';
	if (t.maxUses > 0 && t.uses >= t.maxUses) return 'used';
	return 'active';
}
