<script lang="ts">
	import { Button, FieldNote, TagBox } from '#lib/ui/index.js';
	import { system } from '#lib/api.js';
	import { m } from '#lib/paraglide/messages.js';
	import { cidrOf, splitCidrs } from './cidr.js';

	/** The networks of one rule list as tags inside the field they are typed in. */
	let { cidrs = $bindable(), onerror }: { cidrs: string[]; onerror: (e: unknown) => void } = $props();

	const id = $props.id();
	let input: HTMLInputElement;
	let draft = $state('');
	let error = $state('');

	// take puts every address of text in the list once, in the form the server stores, and returns the rest
	function take(text: string): string {
		const { cidrs: found, rest } = splitCidrs(text);
		for (const cidr of found) if (!cidrs.includes(cidr)) cidrs.push(cidr);
		return rest;
	}

	// what is no address stays in the field
	function commit(text = draft) {
		draft = take(text);
		error = draft ? m.rules_cidr_invalid() : '';
	}

	// flush takes the typed text along before a save; false: it is no address, the error shows at the field
	export function flush(): boolean {
		commit();
		if (draft) input.focus();
		return !draft;
	}

	function onkeydown(event: KeyboardEvent) {
		if (event.key === 'Enter') {
			event.preventDefault();
			commit();
		} else if (event.key === 'Backspace' && !draft && !event.repeat) {
			// a held key stops at the last tag of the text, it does not wipe the list
			cidrs.pop();
		}
	}

	function onpaste(event: ClipboardEvent) {
		const text = event.clipboardData?.getData('text') ?? '';
		// one address: the browser pastes it
		if (!/[\s,]/.test(text.trim())) return;
		event.preventDefault();
		commit(draft.slice(0, input.selectionStart ?? 0) + text + draft.slice(input.selectionEnd ?? 0));
	}

	async function useMyIP() {
		try {
			const { ip } = await system.getClientIP({});
			if (cidrOf(ip)) {
				take(ip);
				// the message of a refused answer goes; a wrong typed address keeps its own
				if (!splitCidrs(draft).rest) error = '';
			} else error = m.rules_cidr_invalid();
		} catch (e) {
			onerror(e);
		}
	}
</script>

<div class="rules">
	<div class="field">
		<TagBox
			{id}
			label={m.rules_networks()}
			tags={cidrs.map((cidr) => ({ value: cidr, label: cidr }))}
			error={!!error}
			removeLabel={(name) => m.common_remove_named({ name })}
			onremove={(cidr) => cidrs.splice(cidrs.indexOf(cidr), 1)}
		>
			<input
				{id}
				bind:this={input}
				bind:value={draft}
				class="miso-tags__control network"
				placeholder={cidrs.length ? m.rules_cidr_placeholder() : '10.0.0.0/8'}
				autocomplete="off"
				spellcheck="false"
				aria-invalid={!!error || undefined}
				aria-describedby="{id}-note"
				{onkeydown}
				{onpaste}
				oninput={() => (error = '')}
			/>
		</TagBox>
		<FieldNote id="{id}-note" hint={m.rules_cidr_hint()} {error} />
	</div>
	<div class="actions">
		<Button type="button" size={40} variant="plain" onclick={() => (commit(), input.focus())}>{m.rules_add_network()}</Button>
		<Button type="button" size={40} variant="plain" onclick={useMyIP}>{m.rules_my_ip()}</Button>
	</div>
</div>

<style>
	.rules {
		display: flex;
		flex-wrap: wrap;
		gap: var(--miso-sp-08);
		align-items: flex-start;
	}

	.field {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-04);
		flex: 1 1 320px;
		min-width: 0;
	}

	/* the text goes after the last tag, on a row of its own when little is left */
	.network {
		flex: 1 1 14ch;
		min-width: 0;
		height: 24px;
		padding: 0;
		border: 0;
		background: none;
		font: inherit;
		letter-spacing: inherit;
		color: inherit;
		outline: none;
	}

	/* the buttons line up with an empty field, and wrap under it on a narrow screen, one below the other if need be */
	.actions {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-08);
		min-height: 60px;
	}
</style>
