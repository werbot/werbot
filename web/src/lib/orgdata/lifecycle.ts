// What the pages say about an organization that is not active, or whose plan is frozen.
import { m } from '#lib/paraglide/messages.js';

const DAY = 24 * 60 * 60 * 1000;

/** The earliest date of a purge of what is deleted now: recordings under retention only make it later. */
export function earliestPurge(now: Date): Date {
	return new Date(now.getTime() + 30 * DAY);
}

/** The days, rounded up, until the data of a deleted organization goes; 0 once the date has come. */
export function daysLeft(purgeAfter: Date, now: Date): number {
	return Math.max(0, Math.ceil((purgeAfter.getTime() - now.getTime()) / DAY));
}

/** Whether the page offers to restore. The server can still refuse: its answer does not say so before. */
export function canRestore(state: string, role: string): boolean {
	return state === 'pending_deletion' && role === 'owner';
}

/** A state in words; one the page does not know shows as the server sends it. */
export function stateLabel(state: string): string {
	const words: Partial<Record<string, () => string>> = {
		active: m.instance_orgs_state_active,
		suspended: m.instance_orgs_state_suspended,
		blocked: m.instance_orgs_state_blocked,
		pending_deletion: m.instance_orgs_state_pending
	};
	return words[state]?.() ?? state;
}

export type OrgAction = 'suspend' | 'block' | 'resume' | 'delete';

/** What an instance admin can do with an organization in state. */
export function orgActions(state: string): OrgAction[] {
	if (state === 'active') return ['suspend', 'block', 'delete'];
	if (state === 'suspended') return ['block', 'resume', 'delete'];
	if (state === 'blocked') return ['suspend', 'resume', 'delete'];
	return state === 'pending_deletion' ? ['resume'] : [];
}

/** The line a removal dialog adds while the plan is frozen; '' otherwise. */
export function frozenNote(planState?: string): string {
	return planState === 'frozen' ? m.frozen_removal_note() : '';
}

/** The banner of an organization that waits for its deletion. */
export function pendingBanner(purgeAfter: Date | undefined, now: Date): string {
	if (!purgeAfter) return m.error_org_pending_deletion();
	const days = daysLeft(purgeAfter, now);
	return days ? m.banner_org_deletion_in({ days }) : m.banner_org_deletion_due();
}
