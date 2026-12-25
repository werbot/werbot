// The state of the customer's Support access page and what its actions do.
import { invalidateAll } from '$app/navigation';
import { page } from '$app/state';
import { toast } from '#lib/ui/index.js';
import { settings, supportAccess } from '#lib/api.js';
import { failToast } from '#lib/errors.js';
import { roleName } from '#lib/features.js';
import type { SupportAccessRequest } from '#lib/gen/werbot/v1/support_access_pb.js';
import { m } from '#lib/paraglide/messages.js';
import { canDecide } from '#lib/support-access.js';

export class SupportAccessPage {
	requests = $state.raw<SupportAccessRequest[]>([]);
	/** the emergency setting of the organization, and the one chosen */
	saved = $state('allowed');
	emergency = $state('allowed');
	loaded = $state(false);
	failed = $state(false);
	busy = $state(false);
	/** the request of the open window */
	shown = $state.raw<SupportAccessRequest>();
	/** the access whose end waits for a confirmation */
	revoking = $state.raw<SupportAccessRequest>();

	/** owners and admins see the requests; a member asks nothing */
	get manager() {
		return ['owner', 'admin'].includes(roleName(page.data.session.role));
	}

	get owner() {
		return canDecide(roleName(page.data.session.role));
	}

	private async refresh() {
		const [list, org] = await Promise.all([supportAccess.listRequests({}), settings.getSettings({})]);
		this.requests = list.requests;
		this.saved = this.emergency = org.settings?.supportEmergencyAccess || 'allowed';
		this.loaded = true;
	}

	// a failed load toasts and swaps the lists for LoadFailed until a reload succeeds
	load = async () => {
		if (!this.manager) return;
		await this.refresh().then(() => void (this.failed = false), (e) => ((this.failed = true), failToast(e)));
	};

	open = (r: SupportAccessRequest) => (this.shown = r);

	// After a call, also a refused one, the lists and the layout's banner show the state of the server
	private async act(call: () => Promise<unknown>, done: string): Promise<boolean> {
		this.busy = true;
		let ok = true;
		try {
			await call();
			toast({ tone: 'success', text: done });
		} catch (e) {
			ok = false;
			failToast(e);
		}
		await this.load();
		await invalidateAll();
		this.busy = false;
		return ok;
	}

	// the window stays after a refusal, with the fresh state of its request; one opened meanwhile stays as it is
	private async decide(call: (req: { id: string }) => Promise<unknown>, done: string) {
		const id = this.shown?.id;
		if (!id) return;
		const ok = await this.act(() => call({ id }), done);
		if (this.shown?.id === id) this.shown = ok ? undefined : this.requests.find((r) => r.id === id);
	}

	approve = () => this.decide((req) => supportAccess.approveRequest(req), m.support_access_approved());
	deny = () => this.decide((req) => supportAccess.denyRequest(req), m.support_access_denied());

	revoke = async () => {
		const id = this.revoking?.id;
		if (!id) return;
		const ok = await this.act(() => supportAccess.revokeAccess({ id }), m.support_access_revoked());
		if (this.revoking?.id === id) this.revoking = ok ? undefined : this.requests.find((r) => r.id === id && r.status === 'active');
	};

	saveEmergency = async (e: { preventDefault(): void }) => {
		e.preventDefault();
		this.busy = true;
		try {
			const res = await settings.updateSettings({ settings: { supportEmergencyAccess: this.emergency }, updateMask: { paths: ['support_emergency_access'] } });
			this.saved = this.emergency = res.settings?.supportEmergencyAccess || 'allowed';
			toast({ tone: 'success', text: m.settings_saved() });
		} catch (err) {
			failToast(err);
		}
		this.busy = false;
	};
}
