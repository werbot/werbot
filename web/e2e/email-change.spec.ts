import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginWithNext } from './support/auth';
import { latestEmailLink } from './support/mail';
import { mailingReplica } from './support/support-access';

const NEXT = 'bob.next@example.com';

test('a change of the own email shows as pending until the person cancels it, and its link is dead then', async ({ page, browser, baseURL }) => {
	test.setTimeout(90_000); // starts a server
	const email = page.getByLabel(en.field_email, { exact: true });
	const pending = page.getByText(en.profile_email_pending.replace('{email}', NEXT));
	await page.goto('/login?next=%2Fprofile');
	await loginWithNext(page, BOB);
	await expect(page).toHaveURL('/profile');

	// only a server with mail delivery takes the change; the stand shares its database, sessions and mail queue
	const replica = await mailingReplica();
	try {
		await page.goto(`${replica.url}/profile`);
		await expect(email).toHaveValue(BOB.email);
		await email.fill(NEXT);
		// the form for a new password asks for the current one too
		await page.locator('form', { has: email }).getByLabel(en.profile_password_current).fill(BOB.password);
		await page.getByRole('button', { name: en.profile_save, exact: true }).click();
		await expect(pending).toBeVisible();
		await expect(email).toHaveValue(BOB.email);
		await page.goto('/profile');
	} finally {
		await replica.stop(); // from here on the stand alone sends the letter
	}
	const link = await latestEmailLink(NEXT, 'confirm-email');

	await expect(pending).toBeVisible();
	// the button stands inside the form of the profile: it cancels, and saves nothing
	let saves = 0;
	page.on('request', (r) => void (r.url().endsWith('/werbot.v1.ProfileService/UpdateProfile') && saves++));
	await page.getByRole('button', { name: en.profile_email_cancel, exact: true }).click();
	await expect(page.locator('.miso-toast').filter({ hasText: en.profile_email_canceled })).toBeVisible();
	await expect(pending).toHaveCount(0);
	expect(saves).toBe(0);
	await page.reload();
	await expect(email).toHaveValue(BOB.email);
	await expect(pending).toHaveCount(0);

	const reader = await browser.newContext({ baseURL }); // the link needs no session
	const letter = await reader.newPage();
	await letter.goto(new URL(link).pathname);
	await letter.getByRole('button', { name: en.profile_email_confirm_submit, exact: true }).click();
	await expect(letter.locator('.miso-toast').filter({ hasText: en.profile_email_confirm_invalid })).toBeVisible();
	await reader.close();
});
