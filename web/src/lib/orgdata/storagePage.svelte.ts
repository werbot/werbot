// The state of the Organization data page and what its actions do.
import { page } from '$app/state';
import { toast } from '#lib/ui/index.js';
import { orgStorage } from '#lib/api.js';
import { failToast, refusal, serverText } from '#lib/errors.js';
import type { OrgStorage } from '#lib/gen/werbot/v1/organization_pb.js';
import { ownStorageAllowed } from '#lib/limits.js';
import { canChange, movesObjects, saveProblem, toDraft, toRequest, type StorageField } from '#lib/orgdata/storage.js';
import { m } from '#lib/paraglide/messages.js';

export class StoragePage {
	saved = $state.raw<OrgStorage>();
	// recordings of the bucket that is set, or of every own bucket without one
	left = $state(0n);
	draft = $state(toDraft());
	errors = $state<Partial<Record<StorageField, string>>>({});
	loaded = $state(false);
	failed = $state(false);
	busy = $state(false);
	/** the dialog that is open */
	asking = $state<'' | 'change' | 'remove'>('');

	get owner() {
		return canChange(page.data.session.role);
	}

	get allowed() {
		return ownStorageAllowed(page.data.features.planLimits['own_storage']);
	}

	private async refresh() {
		const res = await orgStorage.getStorage({});
		this.saved = res.storage;
		this.left = res.recordingsLeft;
		this.draft = toDraft(this.saved);
		this.errors = {};
		this.loaded = true;
	}

	// a failed load toasts and swaps the card for LoadFailed until a reload succeeds
	load = () => this.refresh().then(() => void (this.failed = false), (e) => ((this.failed = true), failToast(e)));

	/** An error of the last save goes once the form changes. */
	edited = () => (this.errors = {});

	// recordings may have been made since the page opened: a dialog names the count of this moment
	private async recount(): Promise<boolean> {
		this.busy = true;
		try {
			this.left = (await orgStorage.getStorage({})).recordingsLeft;
			return true;
		} catch (e) {
			failToast(e);
			return false;
		} finally {
			this.busy = false;
		}
	}

	// the answer of a change counts too; `named` is what the dialog said, 0 without one
	private tell(left: bigint, named: bigint) {
		if (left > 0n && left !== named) toast({ tone: 'warning', text: m.orgdata_left_behind({ count: String(left) }) });
	}

	submit = async (e: { preventDefault(): void }) => {
		e.preventDefault();
		if (this.saved && movesObjects(this.saved, this.draft)) {
			if (!(await this.recount())) return;
			if (this.left > 0n) {
				this.asking = 'change';
				return;
			}
		}
		await this.save();
	};

	save = async () => {
		const named = this.asking ? this.left : 0n;
		this.asking = '';
		this.errors = {};
		this.busy = true;
		try {
			const res = await orgStorage.setStorage(toRequest(this.draft));
			this.draft.secretAccessKey = '';
			toast({ tone: 'success', text: res.testObjectLeft ? m.orgdata_saved_object_left() : m.orgdata_saved() });
			this.tell(res.recordingsLeft, named);
			await this.load();
		} catch (e) {
			const problem = saveProblem(e);
			if (problem?.field) this.errors = { [problem.field]: problem.text };
			else failToast(problem?.text ?? refusal(serverText(e)));
		}
		this.busy = false;
	};

	askRemove = async () => {
		if (await this.recount()) this.asking = 'remove';
	};

	remove = async () => {
		const named = this.left;
		this.asking = '';
		this.busy = true;
		try {
			const res = await orgStorage.deleteStorage({});
			toast({ tone: 'success', text: m.orgdata_removed() });
			this.tell(res.recordingsLeft, named);
		} catch (e) {
			failToast(e);
		}
		await this.load();
		this.busy = false;
	};
}
