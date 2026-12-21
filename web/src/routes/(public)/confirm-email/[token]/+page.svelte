<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { Button, toast } from '#lib/ui/index.js';
	import { auth } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { confirmError } from '#lib/confirmEmail.js';
	import { m } from '#lib/paraglide/messages.js';

	// a click, not the page load, spends the link: mail scanners open links too
	async function submit(e: SubmitEvent) {
		e.preventDefault();
		try {
			await auth.confirmEmailChange({ token: page.params.token });
			toast({ tone: 'success', text: m.profile_email_confirm_done() });
			await goto('/login');
		} catch (err) {
			failToast(confirmError(err));
		}
	}
</script>

<form onsubmit={submit}>
	<h1>{m.profile_email_confirm_title()}</h1>
	<p>{m.profile_email_confirm_text()}</p>
	<Button type="submit" variant="solid" size={48}>{m.profile_email_confirm_submit()}</Button>
</form>

<style>
	p {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
</style>
