// Extension point: the link from the login page to the sign-up of a cloud.
// The core has none and asks nothing; the Enterprise overlay replaces this
// file. The login page calls it only in a cloud (#lib/signup); null: the
// sign-up is closed.
export type SignupLink = { href: string; text: string };

export async function signupLink(): Promise<SignupLink | null> {
	return null;
}
