export const CERT_WARN_DAYS = 30;

const DAY_MS = 24 * 60 * 60 * 1000;

/** True when the certificate expires within CERT_WARN_DAYS of now, or already has. */
export function certExpiresSoon(notAfter: Date, now: Date): boolean {
	return notAfter.getTime() - now.getTime() <= CERT_WARN_DAYS * DAY_MS;
}
