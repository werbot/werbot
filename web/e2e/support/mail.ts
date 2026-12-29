import { readFile } from 'node:fs/promises';
import { expect } from '@playwright/test';

// Reads the newest LogMailer record for `to` from the server log and returns its first link to `path`.
// A letter may arrive after the call that sends it: with `older`, the link of a letter before it, it waits for another one.
// A letter of mailingReplica gets here too, at the latest with its second try, and its link names that server.
// log: the file of the stand's server, from web/; the Enterprise stand has another one.
export async function latestEmailLink(to: string, path: 'invite' | 'reset-password' | 'confirm-email' | 'profile/delete', older = '', log = 'e2e/.server.log'): Promise<string> {
	const re = new RegExp(`http://localhost:180[89]0/${path}/[A-Za-z0-9_-]{43}`);
	let link = '';
	await expect
		.poll(
			async () => {
				const lines = (await readFile(log, 'utf8').catch(() => '')).split('\n').reverse();
				for (const line of lines) {
					if (!line.startsWith('{')) continue;
					const rec = JSON.parse(line) as { msg?: string; to?: string; body?: string };
					if (rec.msg === 'email (log mailer)' && rec.to === to) {
						link = rec.body?.match(re)?.[0] ?? '';
						return link === older ? '' : link;
					}
				}
				return '';
			},
			{ timeout: 15_000 }
		)
		.not.toBe('');
	return link;
}
