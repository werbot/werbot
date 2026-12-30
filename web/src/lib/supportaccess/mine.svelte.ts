// The state of the instance admin's Support access page: the own requests and what their actions do.
import { goto } from '$app/navigation';
import type { MessageInitShape } from '@bufbuild/protobuf';
import { toast, type SelectOption } from '#lib/ui/index.js';
import { auth, instance, supportAccess } from '#lib/api.js';
import { failToast, serverText } from '#lib/errors.js';
import type { RequestAccessRequestSchema, SupportAccessRequest } from '#lib/gen/werbot/v1/support_access_pb.js';
import { switchOrganization } from '#lib/orgs/switch.js';
import { endAccess } from '#lib/supportaccess/end.svelte.js';
import { m } from '#lib/paraglide/messages.js';

/**
 * The organizations that access can be asked for: every page of the installation, without the caller's own and those
 * that are blocked or being deleted.
 */
export async function requestable(): Promise<SelectOption[]> {
	const mine = new Set((await auth.listMyOrganizations({})).organizations.map((o) => o.id));
	const found: SelectOption[] = [];
	let next = 1;
	while (next) {
		const res = await instance.listOrganizations({ page: next, pageSize: 200 });
		found.push(...res.organizations.filter((o) => o.state !== 'blocked' && o.state !== 'pending_deletion' && !mine.has(o.id)).map((o) => ({ value: o.id, label: o.name })));
		next = res.nextPage;
	}
	return found;
}

export class MyRequests {
	requests = $state.raw<SupportAccessRequest[]>([]);
	loaded = $state(false);
	failed = $state(false);
	busy = $state(false);

	// a failed load toasts and swaps the list for LoadFailed until a reload succeeds
	load = async () => {
		try {
			this.requests = (await supportAccess.listRequests({ mine: true })).requests;
			this.loaded = true;
			this.failed = false;
		} catch (e) {
			this.failed = true;
			failToast(e);
		}
	};

	/** The request as the server made it; undefined after a refusal, which is toasted. */
	send = async (req: MessageInitShape<typeof RequestAccessRequestSchema>) => {
		this.busy = true;
		let made: SupportAccessRequest | undefined;
		try {
			made = (await supportAccess.requestAccess(req)).request;
			toast({ tone: 'success', text: made?.status === 'active' ? m.support_access_started() : m.support_access_sent() });
			await this.load();
		} catch (e) {
			failToast(serverText(e));
		}
		this.busy = false;
		return made;
	};

	/** Opens the organization of an active access: this session is replaced by one there. */
	open = async (r: SupportAccessRequest) => {
		this.busy = true;
		// a temporary member signs in at no identity provider
		if (await switchOrganization({ id: r.orgId, name: r.orgName, ssoMethods: [] }, '/')) location.assign('/');
		else await this.load();
		this.busy = false;
	};

	/** Ends an active access, or takes back a pending request; the words follow what the server did. */
	end = async (r: SupportAccessRequest) => {
		this.busy = true;
		const out = await endAccess(r.id);
		// this session is of the person's own organization: its end has nothing to do with the access
		if (out === 'signedout') {
			failToast(m.error_unauthenticated());
			await goto('/login');
		} else {
			if (out !== 'failed') toast({ tone: 'success', text: out.status === 'expired' ? m.support_access_withdrawn() : m.support_access_ended() });
			await this.load();
		}
		this.busy = false;
	};
}
