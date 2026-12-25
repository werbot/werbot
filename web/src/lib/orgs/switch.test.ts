import { Code, ConnectError } from '@connectrpc/connect';
import { expect, test, vi } from 'vitest';
import { consentTarget, enterConsent, isolate, matchOrganization, openOrganization, switchOrganization, type Org, type SwitchDeps } from './switch.js';
import { m } from '#lib/paraglide/messages.js';

const data = vi.hoisted(() => ({ support: false }));
vi.mock('$app/state', () => ({ page: { data } }));

const ACME: Org = { id: '0b5c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3', name: 'Acme', ssoMethods: [] };
const BETA: Org = { id: '1c6d2e3f-4051-4b6c-9d7e-8f90a1b2c3d4', name: 'Beta', ssoMethods: [] };
const SSO: Org = {
	id: '2d7e3f40-5162-4c7d-ae8f-90a1b2c3d4e5',
	name: 'Gamma',
	ssoMethods: [{ idpId: 'idp-1', idpKind: 'oidc', password: false }]
};
const refused = (msg: string) => new ConnectError(msg, Code.FailedPrecondition);

function deps(switchOrg: SwitchDeps['switchOrg'], stepUp = vi.fn().mockResolvedValue(true)) {
	return { switchOrg: vi.fn(switchOrg), stepUp, go: vi.fn(), fail: vi.fn(), announce: vi.fn(), refresh: vi.fn().mockResolvedValue(undefined) };
}

test('switches and reloads', async () => {
	const d = deps(async () => ({}));
	await openOrganization(BETA, d);
	expect(d.switchOrg).toHaveBeenCalledWith(BETA.id);
	expect(d.announce).toHaveBeenCalledOnce();
	expect(d.go).toHaveBeenCalledWith('/');
	expect(d.fail).not.toHaveBeenCalled();
});

test('requires sso redirects to idp', async () => {
	const d = deps(async () => Promise.reject(refused('organization requires sso: failed precondition')));
	await expect(switchOrganization(SSO, '/cli/authorize?id=7', d)).resolves.toBe(false);
	expect(d.go).toHaveBeenCalledWith('/api/oidc/idp-1/start?next=%2Fcli%2Fauthorize%3Fid%3D7');
	expect(d.announce).not.toHaveBeenCalled();

	// a form provider opens its login form, which returns to next as well
	const form: Org = { ...SSO, ssoMethods: [{ idpId: 'ldap-1', idpKind: 'ldap', password: true }] };
	const f = deps(async () => Promise.reject(refused('organization requires sso: failed precondition')));
	await switchOrganization(form, '/device?user_code=AB', f);
	expect(f.go).toHaveBeenCalledWith('/login?idp=ldap-1&next=%2Fdevice%3Fuser_code%3DAB');

	// no provider to send the browser to: a toast, no redirect
	const none = deps(async () => Promise.reject(refused('organization requires sso: failed precondition')));
	await expect(switchOrganization(BETA, '/', none)).resolves.toBe(false);
	expect(none.go).not.toHaveBeenCalled();
	expect(none.fail).toHaveBeenCalledOnce();
});

test('mfa required opens step-up and retries once', async () => {
	const d = deps(vi.fn().mockRejectedValueOnce(refused('mfa required: failed precondition')).mockResolvedValueOnce({}));
	await expect(switchOrganization(BETA, '/', d)).resolves.toBe(true);
	expect(d.stepUp).toHaveBeenCalledOnce();
	expect(d.switchOrg).toHaveBeenCalledTimes(2);
	expect(d.announce).toHaveBeenCalledOnce();

	// a second refusal after the retry is a toast, not a second dialog
	const again = deps(async () => Promise.reject(refused('mfa required: failed precondition')));
	await expect(switchOrganization(BETA, '/', again)).resolves.toBe(false);
	expect(again.stepUp).toHaveBeenCalledOnce();
	expect(again.switchOrg).toHaveBeenCalledTimes(2);
	expect(again.fail).toHaveBeenCalledOnce();

	// a cancelled dialog stops without a retry or a toast
	const cancel = deps(async () => Promise.reject(refused('mfa required: failed precondition')), vi.fn().mockResolvedValue(false));
	await expect(switchOrganization(BETA, '/', cancel)).resolves.toBe(false);
	expect(cancel.switchOrg).toHaveBeenCalledOnce();
	expect(cancel.fail).not.toHaveBeenCalled();
	expect(cancel.go).not.toHaveBeenCalled();
});

test('another refusal is a toast and no reload', async () => {
	const d = deps(async () => Promise.reject(new ConnectError('organization not found: not found', Code.NotFound)));
	await openOrganization(BETA, d);
	expect(d.fail).toHaveBeenCalledOnce();
	expect(d.go).not.toHaveBeenCalled();
	expect(d.announce).not.toHaveBeenCalled();
});

test('a restricted switch says why, also to a person of support', async () => {
	const restricted = async () => Promise.reject(refused('sign in again to open another organization: failed precondition'));
	const idp = deps(restricted);
	await openOrganization(BETA, idp);
	expect(idp.fail).toHaveBeenCalledWith(m.org_switch_restricted());

	data.support = true;
	const support = deps(restricted);
	await openOrganization(BETA, support);
	expect(support.fail).toHaveBeenCalledWith(m.org_switch_support());
	data.support = false;
});

test('matches org_hint by id or name', () => {
	const orgs = [ACME, BETA];
	expect(matchOrganization(BETA.id, orgs)).toBe(BETA);
	// the spellings uuid.Parse takes on the server
	expect(matchOrganization(BETA.id.toUpperCase(), orgs)).toBe(BETA);
	expect(matchOrganization(`urn:uuid:${BETA.id}`, orgs)).toBe(BETA);
	expect(matchOrganization(`{${BETA.id}}`, orgs)).toBe(BETA);
	expect(matchOrganization(BETA.id.replaceAll('-', ''), orgs)).toBe(BETA);
	expect(matchOrganization('bEtA', orgs)).toBe(BETA);
	expect(matchOrganization('Delta', orgs)).toBeUndefined();
	expect(matchOrganization('', orgs)).toBeUndefined();
	// an id hint matches only the id: an organization named like an id is not it
	const named: Org = { id: '3e8f4051-6273-4d8e-bf90-a1b2c3d4e5f6', name: BETA.id, ssoMethods: [] };
	expect(matchOrganization(BETA.id, [named])).toBeUndefined();
});

test('ambiguous name matches nothing', () => {
	const twin: Org = { ...BETA, id: '4f905162-7384-4e9f-80a1-b2c3d4e5f607', name: 'BETA' };
	expect(matchOrganization('beta', [ACME, BETA, twin])).toBeUndefined();
	expect(matchOrganization(twin.id, [ACME, BETA, twin])).toBe(twin);
});

test('consent target: here, switch, missing or restricted', () => {
	const mine = { organizations: [ACME, BETA], restricted: false };
	expect(consentTarget('', mine, ACME)).toEqual({ kind: 'here' });
	expect(consentTarget('acme', mine, ACME)).toEqual({ kind: 'here' });
	expect(consentTarget('Beta', mine, ACME)).toEqual({ kind: 'switch', org: BETA });
	expect(consentTarget('Delta', mine, ACME)).toEqual({ kind: 'missing' });
	// the server compares a name with the session's organization alone: a twin elsewhere does not matter
	const twin: Org = { ...BETA, id: '4f905162-7384-4e9f-80a1-b2c3d4e5f607', name: 'acme' };
	expect(consentTarget('Acme', { organizations: [ACME, twin], restricted: false }, ACME)).toEqual({ kind: 'here' });
	// a session bound to its organization opens no other
	const bound = { organizations: [ACME], restricted: true };
	expect(consentTarget('Acme', bound, ACME)).toEqual({ kind: 'here' });
	expect(consentTarget('Beta', bound, ACME)).toEqual({ kind: 'restricted' });
});

test('a refused bound session gets the restricted text', async () => {
	const d = deps(async () => Promise.reject(refused('sign in again to open another organization: failed precondition')));
	await expect(switchOrganization(BETA, '/', d)).resolves.toBe(false);
	expect(d.fail).toHaveBeenCalledWith(expect.stringContaining('another organization'));
});

test('a name inside a sentence is isolated from its direction', () => {
	expect(isolate('Acme')).toBe('\u2068Acme\u2069');
});

test('consent switches first, reads the request again, and stops when an agent appears', async () => {
	const order: string[] = [];
	const switchTo = { kind: 'switch' as const, org: BETA };
	const reread = (agentName: string) => vi.fn(async () => (order.push('reread'), { agentName }));
	const d = deps(async () => void order.push('switch'));

	// a CLI client: the same request in both organizations, approve at once
	const cli = reread('');
	await expect(enterConsent(switchTo, '/cli/authorize?id=7', cli, d)).resolves.toEqual({ approve: true, request: { agentName: '' } });
	expect(order).toEqual(['switch', 'reread']);
	expect(d.refresh).toHaveBeenCalledOnce();

	// a URL client describes its agent only in the organization it asked for: show it first
	const mcp = reread('deploy-bot');
	await expect(enterConsent(switchTo, '/cli/authorize?id=7', mcp, d)).resolves.toEqual({ approve: false, request: { agentName: 'deploy-bot' } });

	// no hint, or the session's organization: nothing to switch or read
	const here = reread('');
	await expect(enterConsent({ kind: 'here' }, '/', here, d)).resolves.toEqual({ approve: true });
	await expect(enterConsent({ kind: 'missing' }, '/', here, d)).resolves.toEqual({ approve: false });
	expect(here).not.toHaveBeenCalled();

	// a cancelled step-up or the identity provider's redirect: no read, no approval
	const cancel = deps(async () => Promise.reject(refused('mfa required: failed precondition')), vi.fn().mockResolvedValue(false));
	const sso = deps(async () => Promise.reject(refused('organization requires sso: failed precondition')));
	for (const x of [cancel, sso]) {
		const r = reread('');
		await expect(enterConsent({ kind: 'switch', org: SSO }, '/device?user_code=AB', r, x)).resolves.toEqual({ approve: false });
		expect(r).not.toHaveBeenCalled();
		expect(x.refresh).not.toHaveBeenCalled();
	}
	expect(sso.go).toHaveBeenCalledWith('/api/oidc/idp-1/start?next=%2Fdevice%3Fuser_code%3DAB');

	// a failed read after the switch reaches the caller, which keeps the target
	await expect(enterConsent(switchTo, '/', () => Promise.reject(new Error('gone')), d)).rejects.toThrow('gone');
});
