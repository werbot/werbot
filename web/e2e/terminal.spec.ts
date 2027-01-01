import { execFileSync, spawn } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { rpc } from './support/rpc';

const ssh = 'type.googleapis.com/werbot.connector.ssh.v1.Config';
const telnet = 'type.googleapis.com/werbot.connector.telnet.v1.Config';

let dir = ''; // holds the generated private key
test.afterAll(() => {
	if (dir) rmSync(dir, { recursive: true, force: true });
});

// the embedded gateway registers its "local" pool shortly after the server starts
async function localGateway(page: Page): Promise<string> {
	const pool = async () =>
		((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(pool, { timeout: 30_000 }).toBeTruthy();
	return (await pool()).id;
}

// a resource with a password and a binding for the owner; the binding comes last
async function addResource(page: Page, name: string, type: string, config: object, password: string): Promise<string> {
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name,
		type,
		gatewayId: await localGateway(page),
		config: { '@type': type === 'ssh' ? ssh : telnet, host: '127.0.0.1', ...config }
	});
	await rpc(page, 'werbot.v1.ResourceService/SetCredential', { resourceId: resource.id, kind: 'password', value: btoa(password) });
	const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
	await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: resource.id });
	return resource.id;
}

// opens the terminal from the resource list, waits for `ready` (the target's greeting) and types a line; until the gateway
// sees the new resource (snapshot debounce) the stream closes, so retry
async function typeInTerminal(page: Page, name: string, line: string, marker: string, ready = '') {
	await expect(async () => {
		await page.goto('/resources');
		await page.getByRole('row').filter({ hasText: name }).getByRole('button', { name: en.terminal_open }).click();
		await expect(page).toHaveURL(`/terminal/${name}`);
		await page.getByTestId('xterm').click();
		if (ready) await expect(page.getByTestId('xterm')).toContainText(ready, { timeout: 8_000 });
		await page.keyboard.type(line);
		await page.keyboard.press('Enter');
		await expect(page.getByTestId('xterm')).toContainText(marker, { timeout: 5_000 });
	}).toPass({ timeout: 40_000 });
}

async function webSession(page: Page, resource: string) {
	let found: { id: string; front: string } | undefined;
	await expect
		.poll(
			async () => {
				const { sessions } = await rpc(page, 'werbot.v1.SessionService/ListSessions', {});
				found = (sessions ?? []).find((s: { resourceName: string; front: string }) => s.resourceName === resource && s.front === 'web');
				return found?.id;
			},
			{ timeout: 20_000 }
		)
		.toBeTruthy();
	return found!.id;
}

// the recorded output as one string: the cast holds one event per chunk
async function recording(page: Page, id: string): Promise<string> {
	const url = `/api/recordings/${id}.cast`;
	await expect
		.poll(async () => (await page.request.get(url)).headers()['x-werbot-recording-verified'], { timeout: 20_000 })
		.toBe('true');
	return (await (await page.request.get(url)).text())
		.split('\n')
		.slice(1)
		.filter(Boolean)
		.map((l) => JSON.parse(l))
		.filter((e) => e[1] === 'o')
		.map((e) => e[2])
		.join('');
}

test('web terminal to ssh and telnet is recorded', async ({ page }) => {
	test.setTimeout(150_000);
	await loginAsOwner(page);
	await addResource(page, 'e2e-web-ssh', 'ssh', { port: 2022, login: 'e2e' }, 'e2e-secret');
	await addResource(page, 'e2e-web-telnet', 'telnet', { port: 2023, login: 'e2e' }, 'e2e-telnet');

	await typeInTerminal(page, 'e2e-web-ssh', 'echo werbot-web-marker', 'werbot-web-marker');
	await page.goto('/'); // leaving the page closes the stream and ends the session
	const sshCast = await recording(page, await webSession(page, 'e2e-web-ssh'));
	expect(sshCast).toContain('werbot-web-marker');

	await typeInTerminal(page, 'e2e-web-telnet', 'echo werbot-telnet-marker', 'werbot-telnet-marker', 'Welcome');
	// the password goes to the target only, never to the browser
	await expect(page.getByTestId('xterm')).not.toContainText('e2e-telnet');
	// an ended session keeps its output under the closed banner: the terminal is not recreated
	await rpc(page, 'werbot.v1.SessionService/TerminateSession', { id: await webSession(page, 'e2e-web-telnet'), reason: 'e2e' });
	await expect(page.getByText(en.terminal_closed)).toBeVisible();
	await expect(page.getByTestId('xterm')).toContainText('werbot-telnet-marker');
	await page.goto('/');
	const telnetCast = await recording(page, await webSession(page, 'e2e-web-telnet'));
	expect(telnetCast).toContain('werbot-telnet-marker');
	expect(telnetCast).not.toContain('e2e-telnet');
});

// the event the browser sends to the terminal on Ctrl+V; the system clipboard stays untouched
const paste = (page: Page, text: string) =>
	page.getByTestId('xterm').locator('textarea').evaluate((el, text) => {
		const clipboardData = new DataTransfer();
		clipboardData.setData('text/plain', text);
		el.dispatchEvent(new ClipboardEvent('paste', { clipboardData, bubbles: true, cancelable: true }));
	}, text);

// typed, so that the target echoes the sequence, which then acts on the terminal; a paste would lose its ESC
async function typeSequence(page: Page, rest: string) {
	await page.keyboard.press('Escape');
	await page.keyboard.type(rest);
}

test('a long paste reaches the program whole and as one paste', async ({ page }) => {
	test.setTimeout(150_000);
	await loginAsOwner(page);
	await addResource(page, 'e2e-web-paste', 'ssh', { port: 2022, login: 'e2e' }, 'e2e-secret');
	await typeInTerminal(page, 'e2e-web-paste', 'echo werbot-paste-ready', 'werbot-paste-ready');
	await typeSequence(page, '[?2004h'); // bracketed paste on
	await paste(page, '[mode]');
	await expect(page.getByTestId('xterm')).toContainText('[mode]');

	// three bytes each: a message of 32 KiB ends inside a character
	const text = '€'.repeat(40_000) + 'werbot-paste-end';
	await paste(page, text);
	await expect(page.getByTestId('xterm')).toContainText('werbot-paste-end', { timeout: 20_000 });
	await expect(page.getByText(en.terminal_error)).toBeHidden();
	await page.goto('/');
	expect(await recording(page, await webSession(page, 'e2e-web-paste'))).toContain(`\x1b[200~${text}\x1b[201~`);
});

test('pasted text loses its control codes; keys and answers of the terminal keep them', async ({ page, context }) => {
	test.setTimeout(150_000);
	await loginAsOwner(page);
	await addResource(page, 'e2e-web-codes', 'ssh', { port: 2022, login: 'e2e' }, 'e2e-secret');
	await typeInTerminal(page, 'e2e-web-codes', 'echo werbot-codes-ready', 'werbot-codes-ready');
	const terminal = page.getByTestId('xterm');

	// a paste of the browser itself, from the clipboard
	await context.grantPermissions(['clipboard-read', 'clipboard-write']);
	const pasteClipboard = async (text: string) => {
		await page.evaluate((t) => navigator.clipboard.writeText(t), text);
		await page.keyboard.press(process.platform === 'darwin' ? 'Meta+V' : 'Shift+Insert');
	};
	const text = 'o\x03ne\x1b[201~t\x1awo\u009b31mth\x1cree\té盛😀\x7f';
	const clean = 'one[201~two31mthree\té盛😀';
	await pasteClipboard(text + '[off]');
	await expect(terminal).toContainText('[off]');
	await typeSequence(page, '[?2004h'); // bracketed paste on
	await page.keyboard.type('[mode]');
	await expect(terminal).toContainText('[mode]'); // echoed after the sequence, so the mode is on
	await pasteClipboard(text + '[on]');
	await expect(terminal).toContainText('[on]');

	await page.keyboard.press('ArrowUp');
	for (const key of ['Control+C', 'Control+Z', 'Control+\\', 'Alt+Enter']) await page.keyboard.press(key);
	await typeSequence(page, '[?1006h');
	await typeSequence(page, '[?1000h'); // the terminal reports the mouse
	await expect(terminal.locator('.enable-mouse-events')).toBeVisible();
	await terminal.click();
	await typeSequence(page, '[c'); // the terminal answers what it is
	await page.keyboard.type('asked');
	await expect(terminal).toContainText('asked');
	await page.keyboard.type('answered');
	await expect(terminal).toContainText('answered');

	await page.goto('/');
	const cast = await recording(page, await webSession(page, 'e2e-web-codes'));
	expect(cast).toContain(`${clean}[off]`);
	expect(cast).toContain(`\x1b[200~${clean}[on]\x1b[201~`);
	for (const sent of ['\x1b[A\x03\x1a\x1c\x1b\r', '\x1b[?1;2c']) expect(cast).toContain(sent);
	expect(cast).toMatch(/\x1b\[<0;\d+;\d+M/);
});

// opens the terminal of a target that prints ticks and reads no input at first (deafShell of sshtarget)
async function openDeaf(page: Page, name: string, time: string) {
	await loginAsOwner(page);
	await addResource(page, name, 'ssh', { port: 2022, login: `deaf-${time}` }, 'e2e-secret');
	await expect(async () => {
		await page.goto(`/terminal/${name}`);
		await expect(page.getByTestId('xterm')).toContainText('tick', { timeout: 8_000 });
	}).toPass({ timeout: 40_000 });
	await page.getByTestId('xterm').click();
}

// more than the 2 MiB that the target takes before its program reads
const longText = Array.from({ length: 350_000 }, (_, i) => String(i).padStart(7, '0')).join(' ');

test('output goes on while the program does not read a long paste, which then arrives whole', async ({ page }) => {
	test.setTimeout(240_000);
	await openDeaf(page, 'e2e-web-deaf', '80s');
	const text = `${longText.slice(0, 1_000_000)}\x03${longText.slice(1_000_000)}paste-end`; // a control code in a pasted text is left out and drops nothing
	await paste(page, text);
	await expect(page.getByText(en.terminal_input_waiting)).toBeVisible({ timeout: 15_000 });
	const tick = async () => Number((await page.getByTestId('xterm').textContent())?.match(/tick (\d+)/g)?.at(-1)?.slice(5));
	for (let i = 0; i < 12; i++) {
		const before = await tick();
		await page.waitForTimeout(5_000);
		expect(await tick()).toBeGreaterThan(before);
	}
	await expect(page.getByTestId('xterm')).toContainText('paste-end', { timeout: 90_000 });
	await expect(page.getByText(en.terminal_input_waiting)).toBeHidden();
	await page.goto('/');
	const cast = await recording(page, await webSession(page, 'e2e-web-deaf'));
	expect(cast.includes(`\x1b[200~${text.replace('\x03', '')}\x1b[201~`)).toBe(true);
});

test('Ctrl+C goes past a paste that waits', async ({ page }) => {
	test.setTimeout(150_000);
	await openDeaf(page, 'e2e-web-ctrlc', '25s');
	await paste(page, longText);
	await expect(page.getByText(en.terminal_input_waiting)).toBeVisible({ timeout: 15_000 });
	await page.keyboard.press('Control+C');
	await expect(page.getByText(en.terminal_input_cut)).toBeVisible();
	await page.keyboard.press('Control+C');
	await page.keyboard.type('typed-later');
	await expect(page.getByTestId('xterm')).toContainText('typed-later', { timeout: 60_000 });
	await page.goto('/');
	const cast = await recording(page, await webSession(page, 'e2e-web-ctrlc'));
	const got = cast.slice(cast.indexOf('reading now\r\n') + 'reading now\r\n'.length);
	const end = got.indexOf('\x1b[201~');
	expect(got.slice(end)).toBe('\x1b[201~\x03\x03typed-later');
	expect(end).toBeLessThan(longText.length);
	expect(got.slice(0, end) === '\x1b[200~' + longText.slice(0, end - 6)).toBe(true);
});

test('live view follows an ssh session and terminate ends it', async ({ page }) => {
	test.setTimeout(120_000);
	await loginAsOwner(page);
	dir = mkdtempSync(join(tmpdir(), 'werbot-e2e-'));
	execFileSync('ssh-keygen', ['-q', '-t', 'ed25519', '-N', '', '-f', join(dir, 'id')]);
	await rpc(page, 'werbot.v1.SSHKeyService/AddSSHKey', { name: 'e2e-live', publicKey: readFileSync(join(dir, 'id.pub'), 'utf8') });
	const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});

	const run = () => {
		const p = spawn('ssh', [
			'-tt', '-F', '/dev/null', '-i', join(dir, 'id'), '-p', '2222', '-o', 'BatchMode=yes', '-o', 'IdentitiesOnly=yes',
			'-o', 'ConnectTimeout=3', '-o', 'StrictHostKeyChecking=no', '-o', 'UserKnownHostsFile=/dev/null',
			`${user.login}+e2e-web-ssh@127.0.0.1`
		]);
		const out = { p, stdout: '', done: false };
		p.stdout.on('data', (b) => (out.stdout += b));
		p.on('close', () => (out.done = true));
		return out;
	};
	const active = async () => {
		const { sessions } = await rpc(page, 'werbot.v1.SessionService/ListSessions', { status: 'SESSION_STATUS_ACTIVE' });
		return (sessions ?? []).find((s: { resourceName: string; front: string }) => s.resourceName === 'e2e-web-ssh' && s.front === 'ssh')?.id;
	};
	let cmd = run();
	try {
		// the owner is refused until the gateway has the binding: start again
		await expect
			.poll(
				async () => {
					if (cmd.done) cmd = run();
					return active();
				},
				{ timeout: 20_000 }
			)
			.toBeTruthy();
		const id = (await active())!;

		await page.goto(`/activity/sessions/${id}`);
		await page.getByRole('button', { name: en.sessions_watch }).click();
		await expect(page).toHaveURL(`/activity/sessions/${id}/live`);
		// the observer sees only what is written after it attached: write until it shows
		await expect(async () => {
			cmd.p.stdin.write('echo werbot-live-marker\n');
			await expect(page.getByTestId('xterm')).toContainText('werbot-live-marker', { timeout: 1_000 });
		}).toPass({ timeout: 15_000 });

		// the live view is read-only: typing into it reaches no one
		await page.getByTestId('xterm').click();
		await page.keyboard.type('echo werbot-observer-input\n');
		await page.waitForTimeout(500);
		expect(cmd.stdout).not.toContain('werbot-observer-input');

		await page.getByRole('button', { name: en.live_terminate, exact: true }).click();
		await page.getByRole('dialog').getByRole('textbox').fill('e2e');
		await page.getByRole('dialog').getByRole('button', { name: en.live_terminate_confirm }).click();
		await expect.poll(() => cmd.done, { timeout: 5_000 }).toBe(true);
		await expect(page.getByText(en.terminal_closed)).toBeVisible();
		await expect
			.poll(async () => (await rpc(page, 'werbot.v1.SessionService/GetSession', { id })).session.endReason, { timeout: 10_000 })
			.toBe('terminated');

		await page.goto('/activity/audit?action=session');
		await expect(page.getByText('session.observe').first()).toBeVisible();
		await expect(page.getByText('session.terminate').first()).toBeVisible();
	} finally {
		cmd.p.kill();
	}
});
