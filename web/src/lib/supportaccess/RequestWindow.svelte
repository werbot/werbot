<script lang="ts">
	import { Badge, Button, Modal, PropertyRow } from '#lib/ui/index.js';
	import { formatDuration } from '#lib/duration.js';
	import { fmt } from '#lib/format.js';
	import type { SupportAccessRequest } from '#lib/gen/werbot/v1/support_access_pb.js';
	import { keepLast } from '#lib/keepLast.svelte.js';
	import RoleLabel from '#lib/members/RoleLabel.svelte';
	import './tall-window.css';
	import { m } from '#lib/paraglide/messages.js';
	import { requester, requestTime, statusName, statusTone, tabOf, timeLabel } from '#lib/support-access.js';

	interface Props {
		/** the request to show; undefined closes the window */
		request: SupportAccessRequest | undefined;
		/** the caller is an owner: a pending request has its buttons */
		canDecide: boolean;
		busy: boolean;
		onapprove: () => void;
		ondeny: () => void;
		onclose: () => void;
	}

	let { request, canDecide, busy, onapprove, ondeny, onclose }: Props = $props();

	// keep the last request on screen while the close animation plays
	const last = keepLast(() => request);
	const view = $derived(request ?? last.value);
	const decidable = $derived(canDecide && view?.status === 'pending');
	const msp = $derived(!!view?.mspName);
	const who = $derived(requester(view?.requesterName ?? ''));
</script>

<!-- a text that the person of support chooses: no longer than leaves room for the text of the access -->
{#snippet box(text: string)}
	<!-- svelte-ignore a11y_no_noninteractive_tabindex (the keyboard scrolls a long text) -->
	<span class="box miso-scroll" tabindex="0"><bdi>{text}</bdi></span>
{/snippet}

{#snippet buttons()}
	<Button size={40} scheme="w" variant="solid" disabled={busy} onclick={ondeny}>{m.support_access_deny()}</Button>
	<Button size={40} variant="solid" disabled={busy} onclick={onapprove}>{m.support_access_approve()}</Button>
{/snippet}

<!-- the only place that gives the access: it says all that the owner gives -->
<Modal open={!!request} {onclose} title={msp ? m.support_access_msp_window_title() : m.support_access_window_title()} width={720} footer={decidable ? buttons : undefined}>
	{#if view}
		<!-- the whole text must fit without scrolling -->
		<div class="support-window tall-window">
			<div class="facts">
				{#if who.name}<PropertyRow label={m.requests_requester()}>{@render box(who.name)}</PropertyRow>{/if}
				<!-- the login says who it is, the name is free text: the login stands by itself and is never cut -->
				<PropertyRow label={m.field_login()}><bdi>{who.login}</bdi></PropertyRow>
				{#if msp}<PropertyRow label={m.support_access_msp()}>{@render box(view.mspName)}</PropertyRow>{/if}
				<PropertyRow label={m.members_role()}><RoleLabel role={view.role} /></PropertyRow>
				<PropertyRow label={m.requests_duration()}>{formatDuration(view.duration)}</PropertyRow>
				<PropertyRow label={m.requests_status()}>
					<Badge tone={statusTone(view.status)}>{statusName(view.status)}</Badge>
					{#if view.emergency}<Badge tone="alert">{m.support_access_emergency_mark()}</Badge>{/if}
				</PropertyRow>
				{#if view.ticket}<PropertyRow label={m.requests_ticket_label()}>{@render box(view.ticket)}</PropertyRow>{/if}
				<PropertyRow label={timeLabel(tabOf(view.status))}>{fmt(requestTime(view))}</PropertyRow>
			</div>
			<!-- the reason is the requester's words: captioned, never markup, in a box as above -->
			<div>
				<span class="caption" id="support-reason">{m.requests_reason()}</span>
				<!-- svelte-ignore a11y_no_noninteractive_tabindex (the keyboard scrolls a long reason) -->
				<p class="box reason miso-scroll" role="group" aria-labelledby="support-reason" tabindex="0">{view.reason}</p>
			</div>
			{#if msp}
				<p><strong>{m.support_access_msp_settings_note()}</strong></p>
				<p>{m.support_access_msp_can()}</p>
				<p>{m.support_access_msp_not_see()}</p>
				<p>{m.support_access_msp_cannot()}</p>
				<p>{m.support_access_msp_daily()}</p>
				{#if view.status === 'pending'}<p>{m.support_access_msp_denial_note()}</p>{/if}
			{:else}
				<p><strong>{m.support_access_settings_note()}</strong></p>
				<p>{view.emergency ? m.support_access_can_emergency() : m.support_access_can()}</p>
				<p>{m.support_access_not_see()}</p>
				<p>{m.support_access_cannot()}</p>
				{#if view.status === 'pending'}<p>{m.support_access_denial_note()}</p>{/if}
			{/if}
		</div>
	{/if}
</Modal>

<style>
	.support-window {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
		font: var(--miso-font-ui-13-reg);
	}

	.support-window p {
		margin: 0;
	}

	.facts {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
		column-gap: var(--miso-sp-16);
		/* a name or a ticket may be long and without a space */
		overflow-wrap: anywhere;
	}

	.facts :global(.miso-property) {
		min-height: 22px;
	}

	.caption {
		font: var(--miso-font-caption-11-upper);
		text-transform: uppercase;
		letter-spacing: 0.06em;
		color: var(--miso-txt-tertiary);
	}

	/* a height that cuts a line in half, and a shadow at the lower edge while there is more below: both covers scroll
	   with the text and hide the shadow at its end */
	.box {
		--fill: transparent;
		display: block;
		min-width: 0;
		max-height: 34px;
		overflow: auto;
		background:
			linear-gradient(var(--fill), var(--fill)) bottom / 100% 8px no-repeat local,
			linear-gradient(var(--miso-cont-top), var(--miso-cont-top)) bottom / 100% 8px no-repeat local,
			linear-gradient(transparent, rgb(0 0 0 / 0.2)) bottom / 100% 8px no-repeat,
			linear-gradient(var(--fill), var(--fill)),
			var(--miso-cont-top);
	}

	.reason {
		--fill: var(--miso-inp-filled);
		max-height: 126px;
		padding: 8px 12px;
		border-radius: var(--miso-radius-08);
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}

	@media (max-width: 640px) {
		/* no room to spare: the longest name, ticket and reason, and a wide font, still leave all of the text in view */
		.support-window {
			gap: var(--miso-sp-04);
		}

		.reason {
			max-height: 44px;
		}

		.support-window p:not(.reason) {
			font: var(--miso-font-ui-12-reg);
			line-height: 16px;
		}

		:global(.miso-modal:has(.support-window) .miso-modal__content) {
			padding: 8px 16px;
		}

		:global(.miso-modal:has(.support-window) .miso-modal__buttons) {
			padding: 8px 16px 16px;
		}
	}
</style>
