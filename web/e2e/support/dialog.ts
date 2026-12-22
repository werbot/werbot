import { expect, type Page } from '@playwright/test';

// fits finds the dialog and checks that neither it nor its body scrolls at the size of the project, 1280x720, or at another one that the test has set
export async function fits(page: Page, title: string, size = { width: 1280, height: 720 }) {
	const dialog = page.getByRole('dialog', { name: title });
	await expect(dialog).toBeVisible();
	// the fade and the scale of the dialog have ended, so the check and the screenshot see it as it stays
	await expect.poll(() => dialog.evaluate((el) => el.parentElement!.getAnimations({ subtree: true }).length)).toBe(0);
	const overflow = await dialog.evaluate((el) =>
		[el, ...el.querySelectorAll('*')].filter((n) => getComputedStyle(n).overflowY !== 'visible' && n.scrollHeight > n.clientHeight + 1).map((n) => n.className)
	);
	expect(overflow).toEqual([]);
	expect(page.viewportSize()).toEqual(size);
	const box = (await dialog.boundingBox())!;
	expect(box.y + box.height).toBeLessThanOrEqual(size.height);
	return dialog;
}
