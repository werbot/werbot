import type { Locator, Page } from '@playwright/test';

// shot saves a screenshot for review under .superpowers/<path> only when
// SCREENS=1; no assertion depends on it. mask boxes out what must not be kept, such as tokens.
export async function shot(page: Page, path: string, mask: Locator[] = []): Promise<void> {
	if (process.env.SCREENS === '1') await page.screenshot({ path: `../.superpowers/${path}`, mask });
}
