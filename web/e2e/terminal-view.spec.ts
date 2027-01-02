import { expect, test, type Page } from '@playwright/test';
import { loginAsOwner } from './support/auth';
import { removeNamed } from './support/rpc';
import { addResource } from './support/terminal';

const RESOURCE = 'e2e-view-telnet';

test.afterEach(async ({ page }) => {
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', RESOURCE);
});

// the web terminal on the telnet target, which answers each line with that line: until the gateway has the new resource
// the stream closes, so retry
async function openTerminal(page: Page): Promise<void> {
	await addResource(page, RESOURCE, 'telnet', { port: 2023, login: 'e2e' }, 'e2e-telnet');
	await expect(async () => {
		await page.goto(`/terminal/${RESOURCE}`);
		await expect(page.getByTestId('xterm')).toContainText('Welcome', { timeout: 8_000 });
	}).toPass({ timeout: 40_000 });
}

test('the last row of the web terminal is whole at every window height', async ({ page }) => {
	test.setTimeout(120_000);
	await page.setViewportSize({ width: 1440, height: 900 });
	await loginAsOwner(page);
	await openTerminal(page);
	// how far the last row reaches below the box of the terminal
	const over = () =>
		page.getByTestId('xterm').evaluate(async (host) => {
			// the fit follows the size with the next frames
			for (let i = 0; i < 3; i++) await new Promise(requestAnimationFrame);
			const rows = host.querySelectorAll('.xterm-rows > div');
			const last = rows[rows.length - 1].getBoundingClientRect();
			const box = host.getBoundingClientRect();
			return { over: Math.round((last.bottom - box.bottom) * 10) / 10, box: box.height, rows: rows.length, row: last.height };
		});
	for (const [width, height] of [[1440, 900], [1440, 600], [390, 844]]) {
		await page.setViewportSize({ width, height });
		console.log('LASTROW', `${width}x${height}`, JSON.stringify(await over()));
	}
	// a span of heights longer than a row: one of them leaves the least room
	for (let height = 900; height >= 880; height--) {
		await page.setViewportSize({ width: 1440, height });
		expect.soft((await over()).over, `1440x${height}`).toBeLessThanOrEqual(0);
	}
});
