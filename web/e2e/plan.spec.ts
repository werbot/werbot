import { expect, test, type APIRequestContext } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { removeNamed, rpc } from './support/rpc';

const AGENT = 'e2e-planner';

// token posts a form to the token endpoint as werbot-cli and returns the access token
async function token(request: APIRequestContext, form: Record<string, string>): Promise<string> {
	const res = await request.post('/oauth/token', { form: { client_id: 'werbot-cli', ...form } });
	expect(res.ok(), await res.text()).toBe(true);
	return (await res.json()).access_token;
}

// runToken signs in as the agent the way werbot mcp does: profile refresh token,
// then an RFC 8693 exchange that starts a run
async function runToken(request: APIRequestContext, refreshToken: string): Promise<string> {
	const profile = await token(request, { grant_type: 'refresh_token', refresh_token: refreshToken });
	return token(request, {
		grant_type: 'urn:ietf:params:oauth:grant-type:token-exchange',
		subject_token: profile,
		subject_token_type: 'urn:ietf:params:oauth:token-type:access_token',
		requested_token_type: 'urn:ietf:params:oauth:token-type:access_token',
		scope: `agent:${AGENT}`,
		audience: 'werbot-api',
		werbot_client: 'playwright',
		werbot_reason: 'e2e plan'
	});
}

test('an agent plan shows its steps and decisions and is approved once', async ({ page, request }) => {
	test.setTimeout(90_000);
	await loginAsOwner(page);
	// the embedded gateway registers its "local" pool shortly after the server starts
	const pool = async () =>
		((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(pool, { timeout: 30_000 }).toBeTruthy();
	const local = await pool();
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: 'e2e-plan',
		type: 'ssh',
		gatewayId: local.id,
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
	});
	const { agent } = await rpc(page, 'werbot.v1.AgentService/CreateAgent', { name: AGENT });
	let approvalId = '';
	let ruleId = '';
	try {
		// agent writes need an approval; reads are allowed and secrets denied by the agent baseline
		const created = await rpc(page, 'werbot.v1.PolicyService/CreateCommandRule', {
			name: 'e2e-agent-writes',
			effect: 'approval',
			subjects: { allAgents: true },
			resourceSelector: { resourceIds: [resource.id] },
			classes: ['write']
		});
		ruleId = created.rule.id;
		const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
		await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: resource.id });

		const { refreshToken } = await rpc(page, 'werbot.v1.AgentProfileService/CreateAgentProfile', { agentId: agent.id, label: 'e2e plan' });
		const bearer = await runToken(request, refreshToken);
		const res = await request.post('/werbot.v1.AgentService/ProposePlan', {
			headers: { authorization: `Bearer ${bearer}` },
			data: {
				reason: 'deploy',
				steps: [
					{ resource: 'e2e-plan', text: 'uptime' },
					{ resource: 'e2e-plan', text: 'touch /tmp/plan-e2e' },
					{ resource: 'e2e-plan', text: 'cat /etc/shadow' }
				]
			}
		});
		expect(res.ok(), await res.text()).toBe(true);
		approvalId = (await res.json()).approvalId;
		expect(approvalId).toBeTruthy();

		await page.goto(`/requests?id=${approvalId}`);
		const drawer = page.getByRole('dialog', { name: en.requests_kind_plan });
		const step = (text: string) => drawer.getByRole('row').filter({ hasText: text });
		await expect(step('uptime')).toContainText(en.requests_plan_decision_allow);
		await expect(step('touch /tmp/plan-e2e')).toContainText(en.requests_plan_decision_approval);
		await expect(step('cat /etc/shadow')).toContainText(en.requests_plan_decision_deny);
		await expect(page.getByRole('row').filter({ hasText: en.requests_kind_plan }).first()).toBeVisible();

		await drawer.getByRole('button', { name: en.requests_approve }).click();
		await expect(page.getByText(en.requests_approved)).toBeVisible();
		await expect(drawer.getByText(en.requests_status_approved)).toBeVisible();
		await expect(drawer.getByRole('button', { name: en.requests_approve })).toHaveCount(0);
		approvalId = '';
	} finally {
		// later specs share the database: no pending plan, rule, agent or resource
		if (approvalId) await rpc(page, 'werbot.v1.AccessRequestService/Deny', { id: approvalId, comment: '' }).catch(() => {});
		if (ruleId) await rpc(page, 'werbot.v1.PolicyService/DeleteCommandRule', { id: ruleId });
		await removeNamed(page, 'AgentService', 'Agent', 'agents', AGENT);
		await rpc(page, 'werbot.v1.ResourceService/DeleteResource', { id: resource.id });
	}
});
