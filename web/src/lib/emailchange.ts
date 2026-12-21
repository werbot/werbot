/**
 * The email part of a profile answer (GetProfile, UpdateProfile): `email` is
 * the account's email, which the field shows; `pending` is a new email that
 * waits for the link mailed to it ("" for none). The account's email changes
 * only when that link is followed.
 */
export function profileEmail(res: { user?: { email: string }; pendingEmail: string }): { email: string; pending: string } {
	return { email: res.user?.email ?? '', pending: res.pendingEmail };
}
