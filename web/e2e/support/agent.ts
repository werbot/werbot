import { expect, type APIRequestContext } from '@playwright/test';

// token posts a form to the token endpoint as werbot-cli and returns the access token
export async function token(request: APIRequestContext, form: Record<string, string>): Promise<string> {
	const res = await request.post('/oauth/token', { form: { client_id: 'werbot-cli', ...form } });
	expect(res.ok(), await res.text()).toBe(true);
	return (await res.json()).access_token;
}

// runToken signs in as the agent the way werbot mcp does: profile refresh token,
// then an RFC 8693 exchange that starts a run with reason
export async function runToken(request: APIRequestContext, refreshToken: string, agent: string, reason: string): Promise<string> {
	const profile = await token(request, { grant_type: 'refresh_token', refresh_token: refreshToken });
	return token(request, {
		grant_type: 'urn:ietf:params:oauth:grant-type:token-exchange',
		subject_token: profile,
		subject_token_type: 'urn:ietf:params:oauth:token-type:access_token',
		requested_token_type: 'urn:ietf:params:oauth:token-type:access_token',
		scope: `agent:${agent}`,
		audience: 'werbot-api',
		werbot_client: 'playwright',
		werbot_reason: reason
	});
}
