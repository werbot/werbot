import { expect, test, type Locator, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { openNew } from './support/resources';
import { removeNamed, rpc } from './support/rpc';
import { shot } from './support/screens';

// what every window of the app shares: its footer, the keyboard and the number fields
const TEAM = 'e2e-dialogs';

test.use({ viewport: { width: 1440, height: 900 } });
test.beforeEach(({ page }) => loginAsOwner(page));
test.afterEach(({ page }) => removeNamed(page, 'TeamService', 'Team', 'teams', TEAM));

const settled = (dialog: Locator) => expect.poll(() => dialog.evaluate((el) => el.getAnimations().length)).toBe(0);
const focusInside = (dialog: Locator) => dialog.evaluate((el) => el.contains(document.activeElement));

// Tab and Shift+Tab go round inside the window
async function traps(page: Page, dialog: Locator) {
	for (const key of ['Tab', 'Shift+Tab'])
		for (let i = 0; i < 8; i++) {
			await page.keyboard.press(key);
			expect(await focusInside(dialog), `${key} ${i}`).toBe(true);
		}
}

// the footer: grey, a fine line above, the buttons at the right
async function greyFooter(footer: Locator, button: Locator, padding: number) {
	await expect(footer).toHaveCSS('background-color', 'rgb(242, 244, 246)');
	await expect(footer).toHaveCSS('border-top-width', '1px');
	const [box, last] = [(await footer.boundingBox())!, (await button.boundingBox())!];
	expect(box.x + box.width - (last.x + last.width)).toBeCloseTo(padding, 0);
}

for (const size of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
	test(`windows and drawers have a grey footer with the buttons at the right, ${size.width} px`, async ({ page }) => {
		await page.setViewportSize(size);
		await page.goto('/people/members');
		await page.getByRole('button', { name: en.members_invite, exact: true }).click();
		const modal = page.getByRole('dialog', { name: en.members_invite });
		await settled(modal);
		await greyFooter(modal.locator('.miso-modal__buttons'), modal.getByRole('button', { name: en.members_invite_submit }), 28);
		await shot(page, `sdd/plan-web-navigation/screens/u1-modal-${size.width}.png`);

		await page.goto('/policies/commands');
		await page.getByRole('button', { name: en.policies_commands_new }).first().click();
		const drawer = page.getByRole('dialog', { name: en.policies_commands_new });
		await settled(drawer);
		await greyFooter(drawer.locator('.miso-drawer__footer'), drawer.getByRole('button', { name: en.policies_commands_create }), 20);
		await shot(page, `sdd/plan-web-navigation/screens/u1-drawer-${size.width}.png`);

		// the test of a command: its button stands in the footer like any other
		await page.goto('/policies/commands');
		await page.getByRole('button', { name: en.policies_test_title }).click();
		const testing = page.getByRole('dialog', { name: en.policies_test_title });
		await settled(testing);
		await greyFooter(testing.locator('.miso-modal__buttons'), testing.getByRole('button', { name: en.policies_test_run }), 28);
	});
}

test('a window takes the focus, keeps it and gives it back', async ({ page }) => {
	await page.goto('/people/members');
	const invite = page.getByRole('button', { name: en.members_invite, exact: true });
	await invite.press('Enter');
	const modal = page.getByRole('dialog', { name: en.members_invite });
	const email = modal.getByLabel(en.field_email);
	await expect(email).toBeFocused();
	await traps(page, modal);

	// a list opened from the window closes before the window does
	const role = modal.getByRole('combobox', { name: en.members_role });
	await role.press('ArrowDown');
	await expect(page.getByRole('listbox')).toBeVisible();
	await page.keyboard.press('Escape');
	await expect(page.getByRole('listbox')).toHaveCount(0);
	await expect(role).toBeFocused();
	await page.keyboard.press('Escape');
	await expect(modal).toHaveCount(0);
	await expect(invite).toBeFocused();
});

test('a confirmation above a drawer is the only one to take the keyboard', async ({ page }) => {
	await rpc(page, 'werbot.v1.TeamService/CreateTeam', { name: TEAM });
	await page.goto('/people/teams');
	const row = page.getByRole('table').getByRole('button', { name: TEAM, exact: true });
	await row.press('Enter');
	const drawer = page.getByRole('dialog', { name: en.teams_title });
	await expect.poll(() => focusInside(drawer)).toBe(true);
	const remove = drawer.getByRole('button', { name: en.teams_delete });
	await remove.press('Enter');
	const confirm = page.getByRole('dialog', { name: en.teams_delete });
	await expect(confirm.getByRole('button', { name: en.common_cancel })).toBeFocused();
	await traps(page, confirm);
	await page.keyboard.press('Escape');
	await expect(confirm).toHaveCount(0);
	await expect(drawer).toBeVisible();
	await expect(remove).toBeFocused();
	await page.keyboard.press('Escape');
	await expect(drawer).toHaveCount(0);
	await expect(row).toBeFocused();

	// opened from a menu: the focus returns to the button of the menu
	const more = page.getByRole('row', { name: new RegExp(TEAM) }).getByRole('button', { name: en.common_more });
	await more.press('Enter');
	await page.getByRole('menuitem', { name: en.teams_delete }).press('Enter');
	await expect(confirm.getByRole('button', { name: en.common_cancel })).toBeFocused();
	await page.keyboard.press('Escape');
	await expect(more).toBeFocused();

	// opened by a click anywhere on the row: the focus returns to the name
	await page.getByRole('row', { name: new RegExp(TEAM) }).locator('td').nth(1).click();
	await expect.poll(() => focusInside(drawer)).toBe(true);
	await page.keyboard.press('Escape');
	await expect(row).toBeFocused();
});

test('the focus follows the steps of a new resource', async ({ page }) => {
	await page.goto('/resources');
	const add = page.getByRole('button', { name: en.resources_new });
	await add.press('Enter');
	const dialog = page.getByRole('dialog', { name: en.resources_new });
	const first = dialog.getByRole('group').first().getByRole('button').first();
	await expect(first).toBeFocused();
	const databases = dialog.getByRole('button', { name: en.resources_category_databases, exact: true });
	await databases.press('Enter');
	await expect(dialog.getByRole('button', { name: en.resources_type_postgres, exact: true })).toBeVisible();
	await expect(first).toBeFocused();
	await first.press('Enter');
	const name = dialog.getByLabel(en.resources_name);
	await expect(name).toBeFocused();
	await traps(page, dialog);
	const back = dialog.getByRole('button', { name: en.resources_back, exact: true });
	await back.press('Enter');
	await expect(dialog.getByRole('button', { name: en.resources_type_postgres, exact: true })).toBeVisible();
	await expect(first).toBeFocused();
	await back.press('Enter');
	await expect(databases).toBeVisible();
	await expect(first).toBeFocused();
	await page.keyboard.press('Escape');
	await expect(add).toBeFocused();
});

// Chromium steps no number field with the wheel; the check holds that for the browser of the tests
test('a number field has no arrows and does not turn with the wheel', async ({ page }) => {
	await openNew(page);
	const port = page.getByRole('dialog', { name: en.resources_new }).getByLabel(en.resources_ssh_port, { exact: true });
	await expect(port).toHaveCSS('appearance', 'textfield');
	await port.focus();
	await port.hover();
	await page.mouse.wheel(0, 200);
	await page.mouse.wheel(0, -600);
	// the wheel is handled in a later frame
	await page.waitForTimeout(300);
	await expect(port).toHaveValue('22');
});
