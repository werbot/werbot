<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { onMount } from 'svelte';
	import type { Attachment } from 'svelte/attachments';
	import { Button, Divider, FilledField } from '#lib/ui/index.js';
	import { auth } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { LoginExternalResponse, LoginResponse } from '#lib/gen/werbot/v1/auth_pb.js';
	import LoginMfaStep from '#lib/mfa/LoginMfaStep.svelte';
	import { safeNext } from '#lib/next.js';
	import { isolate } from '#lib/orgs/switch.js';
	import { ssoErrorText } from '#lib/sso/login.js';
	import { linkedFormProvider, loginChoice, passwordRefusal, passwordShown, type LoginChoice } from '#lib/sso/startLogin.js';
	import { m } from '#lib/paraglide/messages.js';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();

	let email = $state('');
	let login = $state('');
	let password = $state('');
	// step 2: the ways StartLogin offers for the email; null on step 1
	let choice = $state<LoginChoice | null>(null);
	// the link was clicked: it opens the password field that sso_enforced leaves out
	let passwordLink = $state(false);
	// "Use another email" was clicked: step 1 takes the focus back
	let returned = $state(false);
	// set once the password was right and a second factor is due
	let challenge = $state<LoginResponse | LoginExternalResponse | null>(null);
	// a form identity provider (LDAP) whose login and password form is open: from
	// a step 2 button, or from a /login?idp=<id> link to a provider of one of the
	// signed-in user's organizations, which names that organization too
	let external = $state<{ id: string; name: string; org?: string } | null>(null);

	const next = $derived(safeNext(page.url.searchParams.get('next')));
	const withPassword = $derived(choice !== null && passwordShown(choice, passwordLink));

	// a step change removes the focused button: the new step's first control takes the focus
	const focus: Attachment<HTMLElement> = (el) => el.focus();

	async function done(res: LoginResponse | LoginExternalResponse) {
		if (res.mfaRequired) challenge = res;
		else await goto(next);
	}

	async function submit(e: SubmitEvent) {
		e.preventDefault();
		try {
			if (external) await done(await auth.loginExternal({ idpId: external.id, login, password }));
			else if (!choice) choice = loginChoice((await auth.startLogin({ email })).methods, next);
			else if (withPassword) await done(await auth.login({ email, password }));
		} catch (err) {
			failToast(passwordRefusal(err, passwordLink && !external));
		}
	}

	// back to step 1: another email may offer other ways
	function otherEmail() {
		choice = null;
		passwordLink = false;
		password = '';
		returned = true;
	}

	function closeForm() {
		external = null;
		password = '';
	}

	onMount(() => {
		const failed = ssoErrorText(page.url.searchParams.get('error'));
		if (failed) failToast(failed);
		// any other link opens nothing and says nothing (linkedFormProvider)
		linkedFormProvider(page.url.searchParams.get('idp'), () => auth.listMyOrganizations({})).then((p) => p && (external = p));
	});
</script>

{#if data.noAccounts}
	<h1>{m.auth_login_title()}</h1>
	<p class="operator">{m.auth_no_accounts()}</p>
{:else if challenge}
	<LoginMfaStep
		mfaToken={challenge.mfaToken}
		methods={challenge.methods}
		webauthnOptions={challenge.webauthnOptions}
		ondone={() => goto(next)}
		onback={() => ((challenge = null), (password = ''))}
	/>
{:else if external}
	<form onsubmit={submit}>
		<h1>{m.auth_sso_with({ name: external.name })}</h1>
		{#if external.org}<p class="org">{m.auth_sso_form_org({ org: isolate(external.org) })}</p>{/if}
		<FilledField label={m.field_login()} bind:value={login} required maxlength={256} autocomplete="username" autocapitalize="off" spellcheck={false} />
		<FilledField type="password" label={m.field_password()} bind:value={password} required maxlength={1024} autocomplete="current-password" />
		<Button type="submit" variant="solid" size={48}>{m.auth_login_submit()}</Button>
		<button type="button" class="forgot" onclick={closeForm}>{m.auth_mfa_back()}</button>
	</form>
{:else}
	<!-- one form for both steps: the email stays in it, so password managers see the account -->
	<form onsubmit={submit}>
		<h1>{m.auth_login_title()}</h1>
		<FilledField type="email" label={m.field_email()} bind:value={email} required readonly={choice !== null} autocomplete="username" {@attach returned && !choice && focus} />
		{#if !choice}
			<Button type="submit" variant="solid" size={48}>{m.auth_email_continue()}</Button>
		{:else}
			{#if withPassword}
				<FilledField type="password" label={m.field_password()} bind:value={password} required autocomplete="current-password" {@attach focus} />
				<Button type="submit" variant="solid" size={48}>{m.auth_login_submit()}</Button>
				<a class="forgot" href="/forgot-password">{m.auth_forgot_link()}</a>
				{#if choice.redirects.length + choice.forms.length > 0}<Divider />{/if}
			{/if}
			<!-- without the password form the first provider button takes the focus -->
			{#each choice.redirects as r, i (r.href)}
				<Button type="button" scheme="g" variant="plain" size={48} onclick={() => location.assign(r.href)} {@attach !withPassword && i === 0 && focus}>{m.auth_sso_with({ name: r.name })}</Button>
			{/each}
			{#each choice.forms as f, i (f.id)}
				<Button
					type="button"
					scheme="g"
					variant="plain"
					size={48}
					onclick={() => ((password = ''), (external = f))}
					{@attach !withPassword && choice.redirects.length === 0 && i === 0 && focus}
				>{m.auth_sso_with({ name: f.name })}</Button>
			{/each}
			{#if !withPassword}
				<button type="button" class="forgot" onclick={() => (passwordLink = true)}>{m.auth_with_password()}</button>
			{/if}
			<button type="button" class="forgot" onclick={otherEmail}>{m.auth_other_email()}</button>
		{/if}
		{#if data.signup}
			<!-- the line is there before the answer, so nothing moves when the link comes -->
			<div class="signup">
				{#await data.signup then link}
					<!-- the sign-up pages have a policy of their own: the link loads the document -->
					{#if link}<a class="forgot" href={link.href} data-sveltekit-reload>{link.text}</a>{/if}
				{/await}
			</div>
		{/if}
	</form>
{/if}

<style>
	.org {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-secondary);
	}

	.operator {
		margin: var(--miso-sp-12) 0 0;
		font: var(--miso-font-ui-14-reg);
		color: var(--miso-txt-secondary);
	}

	.signup {
		display: flex;
		justify-content: center;
		min-height: 1lh;
		font: var(--miso-font-ui-12-med);
	}

	/* the public layout styles `.forgot` links; the same look for these buttons */
	button.forgot {
		background: none;
		border: 0;
		padding: 0;
		cursor: pointer;
	}
</style>
