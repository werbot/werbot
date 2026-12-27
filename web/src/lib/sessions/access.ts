import type { Session } from '#lib/gen/werbot/v1/session_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';

/** Watch and terminate: owner and admin for any session, anyone else only for their own. */
export function canControlSession(role: Role | undefined, viewerLogin: string | undefined, sessionLogin: string): boolean {
	if (role === Role.OWNER || role === Role.ADMIN) return true;
	return !!viewerLogin && viewerLogin === sessionLogin;
}

/** Open, or ended by the server without a word of the gateway, which may still run it. */
export function mayRun(s: Pick<Session, 'endedAt' | 'gatewayAway'>): boolean {
	return !s.endedAt || s.gatewayAway;
}
