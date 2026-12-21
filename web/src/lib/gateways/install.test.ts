import { expect, test } from 'vitest';
import { dockerCommand, helmCommand, installCommand } from './install';

const web = 'https://werbot.example.com';
const token = 'wjt_abc';

test('the Linux command passes the token, and the host token only when asked', () => {
	expect(installCommand(web, token)).toBe('curl -fsSL https://werbot.example.com/install.sh | sudo sh -s -- --token wjt_abc');
	expect(installCommand(web, token, 'wht_xyz')).toBe('curl -fsSL https://werbot.example.com/install.sh | sudo sh -s -- --token wjt_abc --with-host wht_xyz');
});

// the addresses of TestInstallScriptPlainHTTP (internal/app): the script refuses what has no command here
test('the Linux command exists for https, and for plain http only when the server is on a loopback address', () => {
	for (const url of [
		'https://ui.example.test',
		'https://ui.example.test/werbot',
		'http://127.0.0.1:8080',
		'http://127.0.0.1',
		'http://localhost',
		'http://localhost:8080',
		'http://[::1]',
		'http://[::1]:8080/werbot'
	]) {
		expect(installCommand(url, token), url).toBe(`curl -fsSL ${url}/install.sh | sudo sh -s -- --token wjt_abc`);
	}
	for (const url of [
		'http://ui.example.test',
		'http://ui.example.test/127.0.0.1',
		'http://127.0.0.1.example.test',
		'http://localhost.example.test',
		'http://localhost@ui.example.com',
		'http://localhost:x@ui.example.com',
		'http://10.0.0.1:8080',
		'http://[::2]',
		''
	]) {
		expect(installCommand(url, token), url).toBeUndefined();
		expect(installCommand(url, token, 'wht_xyz'), url).toBeUndefined();
	}
});

const run = 'docker run -d --name werbot-gateway --restart unless-stopped -v werbot-gateway:/var/lib/werbot -e WERBOT_GATEWAY_SERVER_URL=https://werbot.example.com -e WERBOT_GATEWAY_JOIN_TOKEN=wjt_abc';
const helm = 'helm install werbot-gateway oci://ghcr.io/werbot/charts/werbot-gateway';
const sets = '--set serverURL=https://werbot.example.com --set joinToken=wjt_abc';
const ee = '--set image.repository=ghcr.io/werbot/werbot-ee';

test('docker: a release and a release candidate have a tag in both editions', () => {
	expect(dockerCommand(web, token, '1.5.0')).toBe(`${run} ghcr.io/werbot/werbot:v1.5.0 gateway`);
	expect(dockerCommand(web, token, '1.5.0', 'community')).toBe(`${run} ghcr.io/werbot/werbot:v1.5.0 gateway`);
	expect(dockerCommand(web, token, '1.5.0', 'enterprise')).toBe(`${run} ghcr.io/werbot/werbot-ee:v1.5.0 gateway`);
	expect(dockerCommand(web, token, '1.5.0-rc.1')).toBe(`${run} ghcr.io/werbot/werbot:v1.5.0-rc.1 gateway`);
	expect(dockerCommand(web, token, '1.5.0-rc.1', 'enterprise')).toBe(`${run} ghcr.io/werbot/werbot-ee:v1.5.0-rc.1 gateway`);
});

test('docker: any other version is latest for Community and no command for Enterprise', () => {
	for (const version of ['dev', '', '1.5.1-next', '1.5.0-beta.1', '1.5.0-rc', 'v1.5.0']) {
		expect(dockerCommand(web, token, version)).toBe(`${run} ghcr.io/werbot/werbot:latest gateway`);
		expect(dockerCommand(web, token, version, 'enterprise')).toBeUndefined();
	}
});

test('helm: Community x.y.z pins the chart to the server version', () => {
	expect(helmCommand(web, token, '1.5.0')).toBe(`${helm} --version 1.5.0 ${sets}`);
	expect(helmCommand(web, token, '1.5.0', 'community')).toBe(`${helm} --version 1.5.0 ${sets}`);
});

test('helm: Enterprise has no chart version, only the image of the server version', () => {
	expect(helmCommand(web, token, '1.5.0', 'enterprise')).toBe(`${helm} ${sets} ${ee} --set image.tag=v1.5.0`);
	expect(helmCommand(web, token, '1.5.0-rc.1', 'enterprise')).toBe(`${helm} ${sets} ${ee} --set image.tag=v1.5.0-rc.1`);
});

test('helm: a release candidate has no chart, so Community pins the image only', () => {
	expect(helmCommand(web, token, '1.5.0-rc.1')).toBe(`${helm} ${sets} --set image.tag=v1.5.0-rc.1`);
});

test('helm: any other version leaves chart and image to the chart for Community and has no command for Enterprise', () => {
	for (const version of ['dev', '', '1.5.1-next']) {
		expect(helmCommand(web, token, version)).toBe(`${helm} ${sets}`);
		expect(helmCommand(web, token, version, 'enterprise')).toBeUndefined();
	}
});
