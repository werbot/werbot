<script lang="ts">
	import { Badge } from '#lib/ui/index.js';
	import { formatDuration } from '#lib/duration.js';
	import { fmt } from '#lib/format.js';
	import type { SupportAccessRequest } from '#lib/gen/werbot/v1/support_access_pb.js';
	import RoleLabel from '#lib/members/RoleLabel.svelte';
	import { requestTime, statusName, statusTone } from '#lib/support-access.js';
	import { m } from '#lib/paraglide/messages.js';

	/** the columns that a list of requests has after its first one: reason, role, duration, status, time */
	let { r }: { r: SupportAccessRequest } = $props();
</script>

<td class="reason">
	<span title={r.reason}>{r.reason}</span>
	{#if r.ticket}<span class="muted">{r.ticket}</span>{/if}
</td>
<td><RoleLabel role={r.role} /></td>
<td class="muted">{formatDuration(r.duration)}</td>
<td>
	<Badge tone={statusTone(r.status)}>{statusName(r.status)}</Badge>
	{#if r.emergency}<Badge tone="alert">{m.support_access_emergency_mark()}</Badge>{/if}
	{#if r.mailFailed}<span class="undelivered">{m.support_access_mail_failed()}</span>{/if}
</td>
<td class="muted">{fmt(requestTime(r))}</td>

<style>
	.reason {
		max-width: 260px;
	}

	.reason span {
		display: block;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	.undelivered {
		display: block;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-alert-major);
	}
</style>
