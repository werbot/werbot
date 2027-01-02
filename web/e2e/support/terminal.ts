import { expect, type Page } from '@playwright/test';
import { rpc } from './rpc';

const ssh = 'type.googleapis.com/werbot.connector.ssh.v1.Config';
const telnet = 'type.googleapis.com/werbot.connector.telnet.v1.Config';

// the embedded gateway registers its "local" pool shortly after the server starts
async function localGateway(page: Page): Promise<string> {
	const pool = async () =>
		((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(pool, { timeout: 30_000 }).toBeTruthy();
	return (await pool()).id;
}

// a resource with a password and a binding for the owner; the binding comes last
export async function addResource(page: Page, name: string, type: string, config: object, password: string): Promise<string> {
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
