<script lang="ts">
	import { Icon, Label, type IconName, type LabelColor } from '#lib/ui/index.js';
	import { Role } from '#lib/gen/werbot/v1/user_pb.js';
	import { m } from '#lib/paraglide/messages.js';

	/** role: a Role value of a member or an invite */
	let { role }: { role: number } = $props();

	const roles: Record<number, { icon: IconName; color: LabelColor; text: () => string }> = {
		[Role.OWNER]: { icon: 'crown', color: 'yellow', text: m.role_owner },
		[Role.ADMIN]: { icon: 'roles/team_admin', color: 'lightblue', text: m.role_admin },
		[Role.MEMBER]: { icon: 'roles/user_alt', color: 'lightgrey', text: m.role_member }
	};
	const r = $derived(roles[role]);
</script>

<!-- a member's role as a read-only tag: it changes in the member drawer -->
{#if r}
	<Label variant="soft" color={r.color} size={24}><span class="role"><Icon name={r.icon} size={14} />{r.text()}</span></Label>
{/if}

<style>
	.role {
		display: inline-flex;
		align-items: center;
		gap: 4px;
	}
</style>
