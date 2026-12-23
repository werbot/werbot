<script lang="ts">
	import { timestampFromDate } from '@bufbuild/protobuf/wkt';
	import { SettingsCard } from '#lib/ui/index.js';
	import { fmtDay } from '#lib/format.js';
	import { m } from '#lib/paraglide/messages.js';
	import { earliestPurge } from './lifecycle.js';

	// what a deletion does, for the owner to read before the dialog that asks for it
	let { rotation }: { rotation: boolean } = $props();
</script>

<SettingsCard icon="block" title={m.orgdata_delete()}>
	<p>{m.orgdata_delete_if()}</p>
	<ul>
		<li>{m.orgdata_delete_date({ date: fmtDay(timestampFromDate(earliestPurge(new Date()))) })}</li>
		<li>{m.orgdata_delete_signout()}</li>
		<li>{m.orgdata_delete_export()}</li>
		<li>{m.orgdata_delete_accounts()}</li>
		{#if rotation}<li>{m.orgdata_delete_rotation()}</li>{/if}
		<li>{m.orgdata_delete_locked()}</li>
		<li>{m.orgdata_delete_bucket()}</li>
	</ul>
</SettingsCard>

<style>
	p,
	ul {
		margin: 0;
	}

	ul {
		padding-left: 18px;
	}
</style>
