import { signupLink, type SignupLink } from '#lib/ext/signup.js';

/**
 * The link to the sign-up that the login page shows once it is known; null at
 * once where the installation is no cloud, and nothing is asked there. An
 * error is no link: people sign in as before.
 */
export function openSignup(cloud: boolean): Promise<SignupLink | null> | null {
	return cloud ? signupLink().catch(() => null) : null;
}
