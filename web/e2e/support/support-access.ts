import { execFileSync, spawn } from 'node:child_process';
import { openSync, readFileSync, mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { expect, test, type Browser, type Page } from '@playwright/test';
import en from '../../messages/en.json' with { type: 'json' };
import { loginAsOwner, loginWithNext } from './auth';
import { dbURL } from './db';
import { latestEmailLink } from './mail';
import { rpc } from './rpc';
import { choose } from './select';
import { serverEnv } from './server';
import { totp } from './totp';

export interface Person {
	email: string;
	login: string;
	name: string;
	password: string;
	/** signed in, in a browser context of their own */
	page: Page;
}
export interface Org {
	name: string;
	owner: Person;
}
export type SupportPerson = Person & { secret: string };

// unique per run and per call: every test makes its own organizations and people
const RUN = Date.now().toString(36);
let made = 0;

/** Accepts the invitation of the newest email to the address, in a new browser context; log as in latestEmailLink. */
async function accept(browser: Browser, email: string, name: string, login: string, log?: string): Promise<Person> {
	const link = await latestEmailLink(email, 'invite', '', log);
	const page = await (await browser.newContext()).newPage();
	const password = 'a long password of the specs';
	await rpc(page, 'werbot.v1.MemberService/AcceptInvite', { token: link.split('/').pop(), login, name, password });
	return { email, login, name, password, page };
}

/** An organization of its own with its owner, made by the instance admin of the stand; log as in latestEmailLink. */
export async function newOrg(browser: Browser, kind = 'Customer', who: { org?: string; name?: string; login?: string; domain?: string; log?: string } = {}): Promise<Org> {
	const tag = `${RUN}-${++made}`;
	const email = `${kind.toLowerCase()}-${tag}@${who.domain ?? 'example.com'}`;
	const name = who.org ?? `${kind} ${tag}`;
	const admin = await (await browser.newContext()).newPage();
	await loginAsOwner(admin);
	await rpc(admin, 'werbot.v1.InstanceService/CreateOrganization', { name, ownerEmail: email });
	await admin.context().close();
	return { name, owner: await accept(browser, email, who.name ?? `${kind} owner ${tag}`, who.login ?? `${kind[0].toLowerCase()}-${tag}`, who.log) };
}

/** A member of role that the owner of org invites; log as in latestEmailLink. */
export async function invite(browser: Browser, org: Org, role: 'ROLE_ADMIN' | 'ROLE_MEMBER', domain = 'example.com', log?: string): Promise<Person> {
	const tag = `${RUN}-${++made}`;
	const email = `member-${tag}@${domain}`;
	await rpc(org.owner.page, 'werbot.v1.MemberService/InviteMember', { email, role });
	return accept(browser, email, `Member ${tag}`, `m-${tag}`, log);
}

function standDB(...args: string[]): void {
	execFileSync('go', ['run', './internal/e2e/standdb', ...args], {
		cwd: fileURLToPath(new URL('../../..', import.meta.url)),
		env: { ...process.env, WERBOT_E2E_DATABASE_URL: dbURL },
		stdio: 'inherit'
	});
}

/** The right of an instance admin, by the SQL of docs/organizations.md: the product has no way to give it. */
export const grantAdmin = (email: string): void => standDB('-instance-admin', email);

/** The domain that an organization has added is verified, without the record in real DNS. */
export const verifyDomain = (domain: string): void => standDB('-verify-domain', domain);

/** The organization child gets the parent, as an admin of an MSP creates it with the module of the Enterprise build. */
export const setParent = (child: string, parent: string): void => standDB('-child', child, '-parent', parent);

/** The pending request to child becomes one of its MSP: only the module can ask for one. */
export const mspRequest = (child: string): void => standDB('-msp-request', child);

/** An instance admin of an organization of their own with a confirmed authenticator. */
export async function supportPerson(browser: Browser, who: { org?: string; name?: string; login?: string; log?: string } = {}): Promise<SupportPerson> {
	const { owner } = await newOrg(browser, 'Support', who);
	grantAdmin(owner.email);
	const { secret } = await rpc(owner.page, 'werbot.v1.MFAService/EnrollTOTP', {});
	await rpc(owner.page, 'werbot.v1.MFAService/ConfirmTOTP', { code: totp(secret) });
	return { ...owner, secret };
}

/** Signs in again with the password and the authenticator, after the session was taken away. */
export async function signInAgain(p: SupportPerson): Promise<void> {
	await p.page.goto('/login');
	await loginWithNext(p.page, p);
	// the step after the one that the enrollment spent: a code is accepted once
	await p.page.getByLabel(en.auth_mfa_totp_code).fill(totp(p.secret, Date.now() + 30_000));
	await p.page.getByRole('button', { name: en.auth_mfa_verify }).click();
	await expect(p.page).toHaveURL('/');
}

export const toast = (page: Page, text: string | RegExp) => expect(page.getByText(text).first()).toBeVisible();
/** The banner of an access, an emergency one and one of an MSP included. */
export const banner = (page: Page) => page.getByRole('status').filter({ hasText: /(support|msp) access by .* is active until/i });
export const row = (page: Page, text: string) => page.getByRole('row').filter({ hasText: text });

/** The request is made: the words of it are on the screen and the form is gone. */
export async function sent(page: Page, words: string = en.support_access_sent): Promise<void> {
	await toast(page, words);
	await expect(page.getByRole('dialog', { name: en.support_access_request_title })).toHaveCount(0);
}

export const REASON = 'Investigate the <b>failing</b> deploy';

/** Sends the request form of the console that is on the screen. */
export async function ask(page: Page, org: string, { admin = false, emergency = false } = {}): Promise<void> {
	const form = page.getByRole('dialog', { name: en.support_access_request_title });
	if (!(await form.isVisible())) await page.getByRole('button', { name: en.support_access_request, exact: true }).click();
	await expect(form.getByRole('link', { name: en.support_access_mfa_link })).toHaveAttribute('href', '/profile/mfa');
	await choose(form.getByLabel(en.support_access_organization), org);
	await form.getByLabel(en.requests_reason, { exact: true }).fill(REASON);
	if (admin) await choose(form.getByLabel(en.members_role, { exact: true }), en.role_admin);
	const box = form.getByRole('checkbox', { name: en.support_access_emergency });
	if ((await box.isChecked()) !== emergency) await form.getByText(en.support_access_emergency, { exact: true }).click();
	await expect(form.getByText(en.support_access_emergency_hint)).toHaveCount(emergency ? 1 : 0);
	await form.getByRole('button', { name: emergency ? en.support_access_start_emergency : en.support_access_request_submit }).click();
}

/** The console of the person, on a tab of their requests. */
export const myRequests = (p: Person, tab = 'pending', base = '') => p.page.goto(`${base}/instance/support-access?tab=${tab}`);

/** The customer's page, on a tab. */
export const customer = (p: Person, tab = 'pending') => p.page.goto(`/settings/support-access?tab=${tab}`);

export const approvalWindow = (page: Page) => page.getByRole('dialog', { name: en.support_access_window_title });

/** The owner reads the pending request of who in its window and decides by its button. */
export async function decide(owner: Person, who: string, button: string, done: string): Promise<void> {
	await customer(owner);
	await row(owner.page, who).getByRole('button', { name: button }).click();
	await approvalWindow(owner.page).getByRole('button', { name: button }).click();
	await toast(owner.page, done);
}

/** The list is as wide as its box, so the buttons of its row are in view without a sideways scroll. */
export async function fitsWidth(page: Page, ...buttons: string[]): Promise<void> {
	for (const name of buttons) await expect(page.getByRole('button', { name, exact: true })).toBeInViewport({ ratio: 1 });
	const [has, needs] = await page.locator('table').evaluate((t) => [t.parentElement!.clientWidth, t.parentElement!.scrollWidth]);
	expect(needs).toBe(has);
}

export const approve = (owner: Person, who: string) => decide(owner, who, en.support_access_approve, en.support_access_approved);

export async function statusOfNewest(page: Page): Promise<string> {
	const { requests } = await rpc(page, 'werbot.v1.SupportAccessService/ListRequests', {});
	return requests[0].status;
}

/** The person opens the organization of their active access from the console. */
export async function openCustomer(p: Person, org: string): Promise<void> {
	await myRequests(p, 'active');
	await row(p.page, org).getByRole('button', { name: en.support_access_open_org }).click();
	await expect(p.page).toHaveURL('/');
	await expect(banner(p.page).getByRole('button', { name: en.support_access_end })).toBeVisible();
}

/**
 * A second server on the database of the stand that has mail delivery, as an emergency access needs: its SMTP port is
 * closed, so no email leaves. The stand itself prints its emails to its log, which the specs read.
 */
export async function mailingReplica(): Promise<{ url: string; stop: () => Promise<void> }> {
	const log = openSync(test.info().outputPath('replica.log'), 'w');
	const env = {
		...process.env,
		...serverEnv({ http: 18090, gateway: 18453, ssh: 2232, internal: 18454 }),
		WERBOT_SMTP_HOST: '127.0.0.1',
		WERBOT_SMTP_PORT: '9',
		WERBOT_SMTP_FROM: 'werbot@example.com'
	};
	const server = spawn(fileURLToPath(new URL('../../../bin/werbot-server', import.meta.url)), ['server'], { env, stdio: ['ignore', log, log] });
	const exited = new Promise<void>((done) => server.once('exit', () => done()));
	const healthy = () => fetch('http://127.0.0.1:18090/healthz').then((r) => r.ok, () => false);
	await expect.poll(healthy, { timeout: 30_000 }).toBe(true);
	return {
		url: 'http://localhost:18090',
		stop: async () => {
			server.kill();
			await exited;
		}
	};
}

const SSH_PORT = 2233;

/** A gateway of the customer's own: the pool "local" of the stand belongs to the organization of the setup. */
async function ownGateway(owner: Person, dir: string): Promise<{ id: string; stop: () => Promise<void> }> {
	const { gateway } = await rpc(owner.page, 'werbot.v1.GatewayService/CreateGateway', { name: 'e2e-own' });
	const { token } = await rpc(owner.page, 'werbot.v1.GatewayService/CreateJoinToken', { gatewayId: gateway.id });
	const process_ = spawn(
		fileURLToPath(new URL('../../../bin/werbot-server', import.meta.url)),
		['gateway', '--server', 'http://localhost:18080', '--join-token', token, '--data-dir', join(dir, 'gateway'), '--ssh-addr', `127.0.0.1:${SSH_PORT}`, '--name', 'e2e-own-1'],
		{ stdio: ['ignore', openSync(test.info().outputPath('gateway.log'), 'w'), 'inherit'] }
	);
	const exited = new Promise<void>((done) => process_.once('exit', () => done()));
	return {
		id: gateway.id,
		stop: async () => {
			process_.kill();
			await exited;
		}
	};
}

/**
 * An ssh resource of the customer with a rule that refuses destructive commands, and two commands of the owner on it:
 * one that runs, one that is refused. Both carry the marker. Returns the audit action that names a command with it.
 */
export async function ranCommands(owner: Person, resource: string, marker: string): Promise<string> {
	const dir = mkdtempSync(join(tmpdir(), 'werbot-e2e-'));
	const gateway = await ownGateway(owner, dir);
	try {
		execFileSync('ssh-keygen', ['-q', '-t', 'ed25519', '-N', '', '-f', join(dir, 'id')]);
		await rpc(owner.page, 'werbot.v1.SSHKeyService/AddSSHKey', { name: 'e2e-support', publicKey: readFileSync(join(dir, 'id.pub'), 'utf8') });
		const { resource: made } = await rpc(owner.page, 'werbot.v1.ResourceService/CreateResource', {
			name: resource,
			type: 'ssh',
			gatewayId: gateway.id,
			config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
		});
		await rpc(owner.page, 'werbot.v1.ResourceService/SetCredential', { resourceId: made.id, kind: 'password', value: btoa('e2e-secret') });
		await rpc(owner.page, 'werbot.v1.PolicyService/CreateCommandRule', {
			name: 'e2e-no-delete',
			effect: 'deny',
			subjects: { allUsers: true },
			resourceSelector: { resourceIds: [made.id] },
			classes: ['destructive']
		});
		const { user } = await rpc(owner.page, 'werbot.v1.AuthService/GetSession', {});
		// the binding comes last: a snapshot that lets the owner in already holds the rule
		await rpc(owner.page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: made.id });

		const ssh = (command: string) => {
			try {
				const out = execFileSync(
					'ssh',
					['-F', '/dev/null', '-i', join(dir, 'id'), '-p', String(SSH_PORT), '-o', 'BatchMode=yes', '-o', 'IdentitiesOnly=yes',
						'-o', 'ConnectTimeout=3', '-o', 'StrictHostKeyChecking=no', '-o', 'UserKnownHostsFile=/dev/null',
						`${user.login}+${resource}@127.0.0.1`, command],
					{ encoding: 'utf8', timeout: 5_000, stdio: ['ignore', 'pipe', 'pipe'] }
				);
				return { out, err: '' };
			} catch (e) {
				return { out: '', err: String((e as { stderr?: string }).stderr ?? e) };
			}
		};
		// the gateway enrolls and then sees the new resource after its snapshot debounce
		await expect.poll(() => ssh(`echo ${marker}`).out, { timeout: 30_000 }).toContain(marker);
		expect(ssh(`rm -rf /tmp/${marker}`).out).toBe('');
		// the gateway tells the server about the refusal a moment later
		const named = async () => {
			const { events = [] } = await rpc(owner.page, 'werbot.v1.AuditService/ListEvents', { action: 'session' });
			return events.filter((e: { data?: object }) => JSON.stringify(e.data ?? {}).includes(`rm -rf /tmp/${marker}`)).map((e: { action: string }) => e.action)[0] ?? '';
		};
		await expect.poll(named, { timeout: 20_000 }).toMatch(/^session\./);
		return await named();
	} finally {
		await gateway.stop();
		rmSync(dir, { recursive: true, force: true });
	}
}
