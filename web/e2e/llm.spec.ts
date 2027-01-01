import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { runToken } from './support/agent';
import { loginAsOwner } from './support/auth';
import { removeNamed, rpc } from './support/rpc';

const AGENT = 'e2e-explainer';
const KEY = 'sk-e2e';
// markup characters in the answer must reach the screen as text
const ANSWER = 'Creates <b>one</b> empty file & changes nothing else.';

// fakeLLM stands in for an OpenAI-compatible endpoint on loopback and counts its calls
async function fakeLLM() {
	let calls = 0;
	const srv = createServer((req, res) => {
		req.resume();
		req.on('end', () => {
			calls++;
			res.setHeader('content-type', 'application/json');
			res.end(JSON.stringify({ choices: [{ message: { role: 'assistant', content: ANSWER } }] }));
		});
	});
	await new Promise<void>((r) => srv.listen(0, '127.0.0.1', r));
	const { port } = srv.address() as AddressInfo;
	return { url: `http://127.0.0.1:${port}/v1`, calls: () => calls, close: () => srv.close() };
}

test('llm settings keep the key write-only; an explanation renders as text', async ({ page, request }) => {
	test.setTimeout(90_000);
	const llm = await fakeLLM();
	await loginAsOwner(page);
	const pool = async () =>
		((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(pool, { timeout: 30_000 }).toBeTruthy();
	const local = await pool();
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: 'e2e-explain',
		type: 'ssh',
		gatewayId: local.id,
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
	});
	const { agent } = await rpc(page, 'werbot.v1.AgentService/CreateAgent', { name: AGENT });
	let approvalId = '';
	let ruleId = '';
	try {
		await page.goto('/settings');
		const key = page.getByLabel(en.settings_llm_api_key, { exact: true });
		await page.getByLabel(en.settings_llm_base_url).fill(llm.url);
		await page.getByLabel(en.settings_llm_model, { exact: true }).fill('m');
		await key.fill(KEY);
		await page.getByRole('button', { name: en.settings_save }).click();
		await expect(page.getByText(en.settings_saved)).toBeVisible();
		// write-only: gone from the field at once and after a reload
		await expect(key).toHaveValue('');
		expect(await page.content()).not.toContain(KEY);
		await page.reload();
		await expect(key).toHaveValue('');
		await expect(page.getByText(en.settings_llm_api_key_set, { exact: true })).toBeVisible();
		expect(await page.content()).not.toContain(KEY);

		// a new base URL needs the key again: the save is blocked, nothing is cleared
		const base = page.getByLabel(en.settings_llm_base_url);
		await base.fill(llm.url + '/');
		await expect(page.getByText(en.settings_llm_api_key_needed)).toBeVisible();
		await expect(page.getByRole('button', { name: en.settings_save })).toBeDisabled();
		await page.getByRole('button', { name: en.settings_discard }).click();
		await expect(base).toHaveValue(llm.url);
		await expect(page.getByText(en.settings_llm_api_key_set, { exact: true })).toBeVisible();

		const created = await rpc(page, 'werbot.v1.PolicyService/CreateCommandRule', {
			name: 'e2e-explain-writes',
			effect: 'approval',
			subjects: { allAgents: true },
			resourceSelector: { resourceIds: [resource.id] },
			classes: ['write']
		});
		ruleId = created.rule.id;
		const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
		await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: resource.id });
		const { refreshToken } = await rpc(page, 'werbot.v1.AgentProfileService/CreateAgentProfile', { agentId: agent.id, label: 'e2e explain' });
		const bearer = await runToken(request, refreshToken, AGENT, 'e2e explain');
		const res = await request.post('/werbot.v1.AgentService/ProposePlan', {
			headers: { authorization: `Bearer ${bearer}` },
			data: { reason: 'explain', steps: [{ resource: 'e2e-explain', text: 'touch /tmp/explain-e2e' }] }
		});
		expect(res.ok(), await res.text()).toBe(true);
		approvalId = (await res.json()).approvalId;

		await page.goto(`/activity/requests?id=${approvalId}`);
		const drawer = page.getByRole('dialog', { name: en.requests_kind_plan });
		await drawer.getByRole('button', { name: en.requests_explain }).click();
		await expect(drawer.getByText(ANSWER, { exact: true })).toBeVisible();
		await expect(drawer.locator('.explain__text b')).toHaveCount(0);
		await expect(drawer.getByRole('button', { name: en.requests_explain })).toHaveCount(0);
		// stored: a reopened drawer shows it without the button and without another LLM call
		await page.reload();
		await expect(drawer.getByText(ANSWER, { exact: true })).toBeVisible();
		await expect(drawer.getByText(en.requests_explanation_cached)).toBeVisible();
		expect(llm.calls()).toBe(1);

		await page.goto('/settings');
		await page.getByRole('button', { name: en.settings_llm_clear_key }).click();
		await expect(page.getByText(en.settings_llm_api_key_set, { exact: true })).toHaveCount(0);
	} finally {
		// later specs share the database: no pending plan, rule, agent, resource or LLM settings
		if (approvalId) await rpc(page, 'werbot.v1.AccessRequestService/Deny', { id: approvalId, comment: '' }).catch(() => {});
		if (ruleId) await rpc(page, 'werbot.v1.PolicyService/DeleteCommandRule', { id: ruleId });
		await removeNamed(page, 'AgentService', 'Agent', 'agents', AGENT);
		await rpc(page, 'werbot.v1.ResourceService/DeleteResource', { id: resource.id });
		await rpc(page, 'werbot.v1.SettingsService/UpdateSettings', {
			settings: { llmBaseUrl: '', llmModel: '', llmApiKey: '' },
			updateMask: { paths: ['llm_base_url', 'llm_model', 'llm_api_key'] }
		}).catch(() => {});
		llm.close();
	}
});
