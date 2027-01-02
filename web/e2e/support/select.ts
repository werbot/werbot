import { expect, type Locator } from '@playwright/test';

// choose opens a FilledSelect (found by its label), picks the option with this exact text
// and waits until the list has gone, so the next choose sees only its own list.
export async function choose(field: Locator, option: string) {
	const page = field.page();
	await field.click();
	await page.getByRole('option', { name: option, exact: true }).click();
	await expect(page.getByRole('listbox')).toHaveCount(0);
}
