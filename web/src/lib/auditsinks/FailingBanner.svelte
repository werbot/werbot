<script lang="ts">
	import { Banner } from '#lib/ui/index.js';
	import { m } from '#lib/paraglide/messages.js';

	// a status, not a request error: sinks failing for over an hour (failingNames); link leads to the sinks page
	let { names, link = true }: { names: string[]; link?: boolean } = $props();
</script>

<Banner tone="warning">
	{m.audit_export_banner({ names: names.join(', ') })}
	{#if link}<a href="/settings/audit-export">{m.audit_export_banner_link()}</a>{/if}
</Banner>
