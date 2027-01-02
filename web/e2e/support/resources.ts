import { expect, type Page } from '@playwright/test';
import en from '../../messages/en.json' with { type: 'json' };

// walks the wizard: category tile, then type tile
export async function openNew(page: Page, type = en.resources_type_ssh, category = en.resources_category_servers) {
	await page.goto('/resources');
	await page.getByRole('button', { name: en.resources_new }).click();
	await page.getByRole('button', { name: category, exact: true }).click();
	await page.getByRole('button', { name: type, exact: true }).click();
}

// the wizard and its form fit a laptop screen: the modal body does not scroll
export async function expectNoModalScroll(page: Page) {
	const body = page.getByRole('dialog', { name: en.resources_new }).locator('.miso-modal__content');
	expect(await body.evaluate((el) => el.scrollHeight - el.clientHeight)).toBeLessThanOrEqual(0);
}

// the rare fields of a new resource are folded away until asked for
export async function openMore(page: Page) {
	await page.getByRole('dialog', { name: en.resources_new }).locator('summary', { hasText: en.resources_more_settings }).click();
}
