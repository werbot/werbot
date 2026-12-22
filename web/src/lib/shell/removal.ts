// What a row of LeftoverList is, who may remove it and what a removal answers.
import { toast, type IconName } from '#lib/ui/index.js';
import { failToast, refusal, serverText } from '#lib/errors.js';
import { m } from '#lib/paraglide/messages.js';
import { recheckLeftovers } from './leftovers.svelte.js';

/** One thing left of a function. */
export interface Leftover {
	name: string;
	/** the second line: what it is, or why it cannot be removed */
	detail?: string;
	/** the icon of the page's menu item when absent */
	icon?: IconName;
	/** what the confirmation says */
	confirm: string;
	/** the button, Delete when absent, and its icon */
	action?: string;
	actionIcon?: IconName;
	/** the success toast, Deleted when absent */
	done?: string;
	/** the server refuses the removal as things are: the button is off and detail says why */
	blocked?: boolean;
	ownerOnly?: boolean;
	/** the removal, absent where the role may not remove; a string it resolves to is a warning shown instead of the success toast */
	remove?: () => Promise<unknown>;
}

/** What is left as role may act on it: an owner-only row has no removal for anyone else. */
export async function readLeftovers(source: () => Promise<Leftover[]>, role: string): Promise<Leftover[]> {
	return (await source()).map((i) => (i.ownerOnly && role !== 'owner' ? { ...i, remove: undefined } : i));
}

/** Removes item of the page at href, toasts the answer and asks about that page again, also after a refusal. */
export async function removeLeftover(item: Leftover, href: string): Promise<void> {
	if (!item.remove) return;
	try {
		const warning = await item.remove();
		if (typeof warning === 'string') toast({ tone: 'warning', text: warning });
		else toast({ tone: 'success', text: item.done ?? m.common_deleted() });
	} catch (e) {
		// still in use, for one: the server says why
		failToast(refusal(serverText(e)));
	}
	// after a refusal too: somebody else may have removed it
	recheckLeftovers(href);
}
