import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fromBinary, toBinary } from '@bufbuild/protobuf';
import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { SessionServiceGetSessionResponseSchema } from '../src/lib/gen/werbot/v1/session_pb';
import { loginAsOwner } from './support/auth';
import { rpc } from './support/rpc';

let dir = ''; // holds the generated private key
test.afterAll(() => {
	if (dir) rmSync(dir, { recursive: true, force: true });
});

test('ssh session is listed, replayed and audited', async ({ page }) => {
	test.setTimeout(90_000);
	await loginAsOwner(page);
	dir = mkdtempSync(join(tmpdir(), 'werbot-e2e-'));
	execFileSync('ssh-keygen', ['-q', '-t', 'ed25519', '-N', '', '-f', join(dir, 'id')]);
	await rpc(page, 'werbot.v1.SSHKeyService/AddSSHKey', { name: 'e2e', publicKey: readFileSync(join(dir, 'id.pub'), 'utf8') });
	const { gateways } = await rpc(page, 'werbot.v1.GatewayService/ListGateways', {});
	const local = gateways.find((g: { name: string }) => g.name === 'local');
	expect(local).toBeTruthy();
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: 'e2e-target',
		type: 'ssh',
		gatewayId: local.id,
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
	});
	await rpc(page, 'werbot.v1.ResourceService/SetCredential', { resourceId: resource.id, kind: 'password', value: btoa('e2e-secret') });
	const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
	await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: resource.id });

	// the gateway sees the new resource after its snapshot debounce
	const ssh = () => {
		try {
			return execFileSync(
				'ssh',
				['-F', '/dev/null', '-i', join(dir, 'id'), '-p', '2222', '-o', 'BatchMode=yes', '-o', 'IdentitiesOnly=yes',
					'-o', 'ConnectTimeout=3', '-o', 'StrictHostKeyChecking=no', '-o', 'UserKnownHostsFile=/dev/null',
					`${user.login}+e2e-target@127.0.0.1`, 'echo werbot-e2e-marker'],
				// each attempt fits several times into the poll window
				{ encoding: 'utf8', timeout: 5_000, stdio: ['ignore', 'pipe', 'pipe'] }
			);
		} catch {
			return '';
		}
	};
	await expect.poll(ssh, { timeout: 15_000 }).toContain('werbot-e2e-marker');

	await page.goto('/activity/sessions');
	await expect(page.getByRole('columnheader', { name: en.sessions_col_traffic })).toBeVisible();
	await page.getByRole('link', { name: 'e2e-target' }).first().click();
	await expect(page).toHaveURL(/\/activity\/sessions\/[0-9a-f-]{36}$/);
	const castURL = `/api/recordings/${page.url().split('/').pop()}.cast`;
	await expect
		.poll(async () => (await page.request.get(castURL)).headers()['x-werbot-recording-verified'], { timeout: 20_000 })
		.toBe('true');
	const cast = await (await page.request.get(castURL)).text();
	expect(JSON.parse(cast.split('\n')[0]).version).toBe(2);
	expect(cast).toContain('werbot-e2e-marker');
	await page.reload();
	await expect(page.getByText(en.sessions_recording_verified)).toBeVisible();
	await expect(page.getByTestId('cast-player').locator('.ap-player')).toBeVisible();

	const recordings = '**/api/recordings/*.cast';
	await page.route(recordings, (r) => r.fulfill({ headers: { 'X-Werbot-Recording-Verified': 'false' }, body: cast }));
	await page.reload();
	await expect(page.getByText(en.sessions_recording_failed)).toBeVisible();
	await page.unroute(recordings);
	await page.route(recordings, (r) => r.fulfill({ status: 500 }));
	await page.reload();
	await expect(page.getByText(en.sessions_recording_load_error)).toBeVisible();
	await page.unroute(recordings);

	// a recording that lost chunks says so, also when its check says more
	const card = '**/werbot.v1.SessionService/GetSession';
	await page.route(card, async (r) => {
		const answer = fromBinary(SessionServiceGetSessionResponseSchema, await (await r.fetch()).body());
		answer.session!.recording!.incomplete = true;
		await r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(SessionServiceGetSessionResponseSchema, answer)) });
	});
	await page.reload();
	await expect(page.getByText(en.sessions_recording_incomplete)).toBeVisible();
	await expect(page.getByTestId('cast-player').locator('.ap-player')).toBeVisible();
	await expect(page.getByText(en.sessions_recording_verified)).toHaveCount(0);
	const wide = page.viewportSize()!;
	await page.setViewportSize({ width: 360, height: 800 });
	await page.getByText(en.sessions_recording_incomplete).click({ trial: true }); // nothing covers it
	await page.setViewportSize(wide);
	await page.unroute(card);

	await page.goto('/activity/audit?action=session');
	await expect(page.getByText('session.start').first()).toBeVisible();
	await expect(page.getByText('session.end').first()).toBeVisible();
	await page.getByText('session.start').first().click();
	await expect(page.getByRole('dialog').getByText(resource.id)).toBeVisible();

	// the target of an event about the session leads to the page of that session
	const sessionId = castURL.slice('/api/recordings/'.length, -'.cast'.length);
	await page.goto('/activity/audit?action=recording.finish');
	await page.getByRole('link', { name: `…${sessionId.slice(-8)}` }).click();
	await expect(page).toHaveURL(`/activity/sessions/${sessionId}`);
	await expect(page.getByText(en.sessions_recording_verified)).toBeVisible();
});

test('sftp session shows file operations', async ({ page }) => {
	test.setTimeout(90_000);
	await loginAsOwner(page);
	const keys = mkdtempSync(join(tmpdir(), 'werbot-e2e-'));
	let ruleId = '';
	try {
		execFileSync('ssh-keygen', ['-q', '-t', 'ed25519', '-N', '', '-f', join(keys, 'id')]);
		await rpc(page, 'werbot.v1.SSHKeyService/AddSSHKey', { name: 'e2e-sftp', publicKey: readFileSync(join(keys, 'id.pub'), 'utf8') });
		const { gateways } = await rpc(page, 'werbot.v1.GatewayService/ListGateways', {});
		const local = gateways.find((g: { name: string }) => g.name === 'local');
		expect(local).toBeTruthy();
		// the hints of an ssh resource need the address of its pool; another spec may not have set it
		await rpc(page, 'werbot.v1.GatewayService/UpdateGateway', { id: local.id, sshAddress: '127.0.0.1:2222' });
		const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
			name: 'e2e-sftp',
			type: 'ssh',
			gatewayId: local.id,
			config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
		});
		await rpc(page, 'werbot.v1.ResourceService/SetCredential', { resourceId: resource.id, kind: 'password', value: btoa('e2e-secret') });
		const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
		await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: resource.id });
		// a deletion is destructive: the rule refuses the sftp rm
		const created = await rpc(page, 'werbot.v1.PolicyService/CreateCommandRule', {
			name: 'e2e-sftp-no-delete',
			effect: 'deny',
			subjects: { allUsers: true },
			resourceSelector: { resourceIds: [resource.id] },
			classes: ['destructive'],
			message: 'no deletes'
		});
		ruleId = created.rule.id;

		await page.goto(`/resources/${resource.id}`);
		await expect(page.getByText(`sftp ${user.login}+e2e-sftp@<gateway-host>`)).toBeVisible();

		const content = 'werbot sftp e2e\n';
		writeFileSync(join(keys, 'up.txt'), content);
		writeFileSync(join(keys, 'batch'), `put ${join(keys, 'up.txt')} up.txt\n-rm up.txt\n`);
		// the gateway sees the new resource and rule after its snapshot debounce; "-rm" goes on after the refusal
		let stderr = '';
		const sftp = () => {
			const r = spawnSync(
				'sftp',
				['-F', '/dev/null', '-i', join(keys, 'id'), '-P', '2222', '-o', 'BatchMode=yes', '-o', 'IdentitiesOnly=yes',
					'-o', 'ConnectTimeout=3', '-o', 'StrictHostKeyChecking=no', '-o', 'UserKnownHostsFile=/dev/null',
					'-b', join(keys, 'batch'), `${user.login}+e2e-sftp@127.0.0.1`],
				{ encoding: 'utf8', timeout: 5_000 }
			);
			stderr = r.stderr ?? '';
			return r.status === 0 && stderr.includes('Permission denied');
		};
		await expect.poll(sftp, { timeout: 15_000 }).toBe(true);

		await page.goto('/activity/sessions');
		await page.getByRole('link', { name: 'e2e-sftp' }).first().click();
		await expect(page).toHaveURL(/\/activity\/sessions\/[0-9a-f-]{36}$/);
		const logURL = `/api/recordings/${page.url().split('/').pop()}.querylog`;
		await expect
			.poll(async () => (await page.request.get(logURL)).headers()['x-werbot-recording-verified'], { timeout: 20_000 })
			.toBe('true');
		await page.reload();
		await expect(page.getByRole('columnheader', { name: en.querylog_sha256 })).toBeVisible();
		const sha = createHash('sha256').update(content).digest('hex');
		const put = page.getByRole('row').filter({ has: page.getByRole('cell', { name: 'open', exact: true }) }).filter({ hasText: '/up.txt' });
		await expect(put.getByTitle(sha)).toHaveText(sha.slice(0, 12));
		await expect(put.getByText('allow', { exact: true })).toBeVisible();
		const rm = page.getByRole('row').filter({ has: page.getByRole('cell', { name: 'remove', exact: true }) });
		await expect(rm.getByText('deny', { exact: true })).toBeVisible();
		await expect(rm.getByText('no deletes')).toBeVisible();
	} finally {
		// later specs share the database: no rule refusing their deletions
		if (ruleId) await rpc(page, 'werbot.v1.PolicyService/DeleteCommandRule', { id: ruleId });
		rmSync(keys, { recursive: true, force: true });
	}
});
