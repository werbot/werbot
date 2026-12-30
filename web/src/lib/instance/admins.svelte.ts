// The instance admins of the installation, and taking the right of one away.
import { Code, ConnectError } from '@connectrpc/connect';
import { goto, invalidateAll } from '$app/navigation';
import { toast } from '#lib/ui/index.js';
import { instance } from '#lib/api.js';
import { failToast } from '#lib/errors.js';
import type { InstanceAdmin } from '#lib/gen/werbot/v1/instance_pb.js';
import { m } from '#lib/paraglide/messages.js';

export class InstanceAdmins {
	list = $state.raw<InstanceAdmin[]>([]);
	loaded = $state(false);
	failed = $state(false);
	/** the one whose window is open */
	asking = $state.raw<InstanceAdmin>();
	busy = $state(false);

	// every page: an installation has a few admins
	load = async () => {
		try {
			const found = [];
			let next = 1;
			while (next) {
				const res = await instance.listInstanceAdmins({ page: next, pageSize: 200 });
				found.push(...res.admins);
				next = res.nextPage;
			}
			this.list = found;
			this.failed = false;
			this.loaded = true;
		} catch (e) {
			this.failed = true;
			failToast(e);
		}
	};

	/** Takes the right of the one in the window away; me is the caller's id. */
	remove = async (me: string) => {
		const { id, login } = this.asking!;
		// the window can be closed, and opened for another one, while the server answers
		const close = () => {
			if (this.asking?.id === id) this.asking = undefined;
		};
		this.busy = true;
		try {
			await instance.removeInstanceAdmin({ userId: id });
			toast({ tone: 'success', text: id === me ? m.instance_admins_removed_self() : m.instance_admins_removed({ login }) });
			close();
			// the console is no longer the caller's: with the session read anew the layout drops its menu
			if (id === me) await goto('/', { invalidateAll: true });
			else await this.load();
		} catch (e) {
			const { code, rawMessage } = ConnectError.from(e);
			failToast(code === Code.NotFound ? m.error_admin_gone({ login }) : e);
			if (code === Code.NotFound) {
				close();
				await this.load();
			} else if (code === Code.Unauthenticated) {
				this.asking = undefined;
				await goto('/login');
			} else if (code === Code.PermissionDenied && rawMessage.includes('instance admin')) {
				this.asking = undefined;
				await invalidateAll();
			}
		}
		this.busy = false;
	};
}
