<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { onMount } from 'svelte';
	import { Button, Divider, FilledField } from '#lib/ui/index.js';
	import { auth } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { IdentityProviderRef, LoginExternalResponse, LoginResponse } from '#lib/gen/werbot/v1/auth_pb.js';
	import LoginMfaStep from '#lib/mfa/LoginMfaStep.svelte';
	import { safeNext } from '#lib/next.js';
	import { isSSOError, ssoStartHref } from '#lib/sso/login.js';
	import { m } from '#lib/paraglide/messages.js';

	let email = $state('');
	let login = $state('');
	let password = $state('');
	// set once the password was right and a second factor is due
	let challenge = $state<LoginResponse | LoginExternalResponse | null>(null);
	let providers = $state<IdentityProviderRef[]>([]);
	// a form identity provider (LDAP) whose login and password form is open
	let external = $state<IdentityProviderRef | null>(null);

	const next = $derived(safeNext(page.url.searchParams.get('next')));

	async function done(res: LoginResponse | LoginExternalResponse) {
		if (res.mfaRequired) challenge = res;
		else await goto(next);
	}

	async function submit(e: SubmitEvent) {
		e.preventDefault();
		try {
			await done(external ? await auth.loginExternal({ idpId: external.id, login, password }) : await auth.login({ email, password }));
		} catch (err) {
			failToast(err);
		}
	}

	function choose(p: IdentityProviderRef) {
		password = '';
		// a redirect provider is a server route: a full page load
		if (p.password) external = p;
		else location.assign(ssoStartHref(p, next));
	}

	onMount(async () => {
		if (isSSOError(page.url.searchParams.get('error'))) failToast(m.auth_oidc_failed());
		try {
			providers = (await auth.listIdentityProviders({})).providers;
		} catch (err) {
			failToast(err);
		}
	});
</script>

{#if challenge}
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
		<FilledField label={m.field_login()} bind:value={login} required maxlength={256} autocomplete="username" autocapitalize="off" spellcheck={false} />
		<FilledField type="password" label={m.field_password()} bind:value={password} required maxlength={1024} autocomplete="current-password" />
		<Button type="submit" variant="solid" size={48}>{m.auth_login_submit()}</Button>
		<button type="button" class="forgot" onclick={() => ((external = null), (password = ''))}>{m.auth_mfa_back()}</button>
	</form>
{:else}
	<form onsubmit={submit}>
		<h1>{m.auth_login_title()}</h1>
		<FilledField type="email" label={m.field_email()} bind:value={email} required autocomplete="email" />
		<FilledField type="password" label={m.field_password()} bind:value={password} required autocomplete="current-password" />
		<Button type="submit" variant="solid" size={48}>{m.auth_login_submit()}</Button>
		<a class="forgot" href="/forgot-password">{m.auth_forgot_link()}</a>
		{#if providers.length > 0}
			<Divider />
			{#each providers as p (p.id)}
				<Button type="button" scheme="g" variant="plain" size={48} onclick={() => choose(p)}>{m.auth_sso_with({ name: p.name })}</Button>
			{/each}
		{/if}
	</form>
{/if}

<style>
	/* the public layout styles `.forgot` links; the same look for this button */
	button.forgot {
		background: none;
		border: 0;
		padding: 0;
		cursor: pointer;
	}
</style>
