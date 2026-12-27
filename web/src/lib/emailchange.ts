/**
 * The email part of a profile answer (GetProfile, UpdateProfile): `email` is
 * the account's email, which the field shows; `pending` is a new email that
 * waits for its link ("" for none), also when no link was sent because the
 * address cannot be used: the server does not say so. The account's email
 * changes only when the link is followed.
 */
export function profileEmail(res: { user?: { email: string }; pendingEmail: string }): { email: string; pending: string } {
	return { email: res.user?.email ?? '', pending: res.pendingEmail };
}
