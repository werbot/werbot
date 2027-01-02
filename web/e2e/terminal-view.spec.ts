import { expect, test, type Page } from '@playwright/test';
import { GetFeaturesResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { answer, removeNamed, rpc } from './support/rpc';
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

async function type(page: Page, ...lines: string[]): Promise<void> {
	await page.getByTestId('xterm').click();
	for (const line of lines) {
		await page.keyboard.type(line);
		await page.keyboard.press('Enter');
	}
	await expect(page.getByTestId('xterm')).toContainText(lines.at(-1)!);
}

const numbered = (name: string, count: number) => Array.from({ length: count }, (_, i) => `${name}-${i + 1}`);

// the written part of the row of the screen that ends with text: a whole row of a wide terminal is wider than its view
const row = (page: Page, text: string) => page.locator('.xterm-rows span').filter({ hasText: new RegExp(`${text}\\s*$`) });

test('a watched terminal with more rows than fit shows the newest one', async ({ page, context }) => {
	test.setTimeout(120_000);
	await page.setViewportSize({ width: 1440, height: 1000 });
	await loginAsOwner(page);
	await openTerminal(page);
	const pool = async () => (await rpc(page, 'werbot.v1.SessionService/ListSessions', { status: 'SESSION_STATUS_ACTIVE' })).sessions ?? [];
	let id = '';
	await expect.poll(async () => (id = (await pool()).find((s: { resourceName: string }) => s.resourceName === RESOURCE)?.id ?? '')).not.toBe('');

	const watch = await context.newPage();
	await watch.setViewportSize({ width: 1440, height: 600 });
	// a banner above: the view has less room than the terminal has rows
	await answer(watch, '**/werbot.v1.SystemService/GetFeatures', GetFeaturesResponseSchema, () => ({
		plan: 'free',
		planState: 'free',
		planLimits: { active_humans: 5n },
		usagePeriod: { humans: 5n }
	}));
	await watch.goto(`/activity/sessions/${id}/live`);
	await expect(watch.locator('.banners .miso-banner')).toHaveCount(1);
	const screen = watch.getByTestId('xterm');
	// the observer sees only what is written after it attached: write until it shows
	await expect(async () => {
		await type(page, 'attached');
		await expect(screen).toContainText('attached', { timeout: 1_000 });
	}).toPass({ timeout: 15_000 });

	await type(page, ...numbered('first', 60));
	await expect(row(watch, 'first-60')).toBeInViewport({ ratio: 0.99 });

	// a person who scrolled up stays there
	const box = watch.locator('.stream__screen');
	await box.evaluate((el) => (el.scrollTop = 0));
	await type(page, 'while-reading');
	await expect(screen).toContainText('while-reading');
	await watch.waitForTimeout(300);
	expect(await box.evaluate((el) => el.scrollTop)).toBe(0);
	// and back at the bottom follows again
	await box.evaluate((el) => (el.scrollTop = el.scrollHeight));
	await type(page, ...numbered('later', 5));
	await expect(row(watch, 'later-5')).toBeInViewport({ ratio: 0.99 });
	// a lower window keeps it in view
	await watch.setViewportSize({ width: 1440, height: 500 });
	await expect(row(watch, 'later-5')).toBeInViewport({ ratio: 0.99 });

	// columns that do not fit are scrolled to, not lost
	await watch.setViewportSize({ width: 700, height: 600 });
	await expect.poll(() => box.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeGreaterThan(0);
	await watch.close();
});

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
