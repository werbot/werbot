// The state of the export section and what its actions do.
import { Code, ConnectError } from '@connectrpc/connect';
import { timestampMs, type Timestamp } from '@bufbuild/protobuf/wkt';
import { toast } from '#lib/ui/index.js';
import { members, orgExports } from '#lib/api.js';
import { failToast } from '#lib/errors.js';
import { fmt } from '#lib/format.js';
import type { OrgExport } from '#lib/gen/werbot/v1/organization_pb.js';
import { exportLink, isRunning, nextExport, refusedUntil } from '#lib/orgdata/exports.js';
import { m } from '#lib/paraglide/messages.js';
import { requestStepUp } from '#lib/stepup.svelte.js';

const POLL_MS = 10_000;
// a browser whose clock is far behind would wait longer than a timer can
const LONGEST_MS = 24 * 3_600_000;

export class ExportList {
	list = $state.raw<OrgExport[]>([]);
	/** the logins of the members by user id; undefined until they are known */
	logins = $state.raw<Record<string, string>>();
	/** when the next export is possible; undefined: now */
	next = $state.raw<Timestamp>();
	loaded = $state(false);
	failed = $state(false);
	busy = $state(false);
	/** the dialog that says what the archive has is open */
	asking = $state(false);

	private opened = false;
	// the question in force: an answer to an older one is dropped
	private turn = 0;
	private timer?: ReturnType<typeof setTimeout>;

	/** Loads the list and keeps it fresh until the returned function runs. */
	open = () => {
		this.opened = true;
		void this.load();
		// without the logins the list only does not say who asked
		members.listMembers({}).then((r) => (this.logins = Object.fromEntries(r.members.flatMap((x) => (x.user ? [[x.user.id, x.user.login]] : [])))), () => {});
		return () => {
			this.opened = false;
			clearTimeout(this.timer);
		};
	};

	private async read(onfail: (e: unknown) => void) {
		clearTimeout(this.timer);
		const turn = ++this.turn;
		try {
			const { exports } = await orgExports.listExports({});
			if (turn !== this.turn) return;
			this.list = exports;
			this.loaded = true;
			this.failed = false;
		} catch (e) {
			if (turn !== this.turn) return;
			onfail(e);
		}
		this.wait();
	}

	// asks again while an export runs, a pause after each answer, and once when the next one is possible. A
	// refresh that fails keeps the last list and is silent
	private wait() {
		this.next = nextExport(this.list);
		const pause = this.list.some(isRunning) ? POLL_MS : this.next && Math.min(timestampMs(this.next) - Date.now(), LONGEST_MS);
		if (this.opened && pause) this.timer = setTimeout(() => this.read(() => {}), pause);
	}

	// a failed load toasts and swaps the list for LoadFailed until a reload succeeds
	load = () => this.read((e) => ((this.failed = true), failToast(e)));

	start = async () => {
		this.asking = false;
		this.busy = true;
		try {
			await orgExports.startExport({});
			toast({ tone: 'success', text: m.orgdata_export_started() });
		} catch (e) {
			// another owner was first, or the clock here is ahead: no error
			const until = refusedUntil(e);
			if (until) toast({ text: m.orgdata_export_next({ time: fmt(until) }) });
			else failToast(e);
		}
		await this.load();
		this.busy = false;
	};

	// The link answers a refusal with plain text or nothing, so the page asks before it starts it
	download = async (id: string) => {
		if (this.busy) return;
		this.busy = true;
		try {
			const { export: x } = await orgExports.getExport({ id });
			const link = x && exportLink(x);
			if (!link) await this.load(); // it expired since the list was read
			else if (await admitted(link)) save(link);
		} catch (e) {
			failToast(e);
		}
		this.busy = false;
	};
}

const refused = async (link: string) => {
	const { ok, status } = await fetch(link, { method: 'HEAD', credentials: 'same-origin' });
	if (!ok && status !== 403) throw new ConnectError('', Code.Unavailable);
	return !ok;
};

// The server wants a fresh second factor for each download. HEAD starts none, and once GetExport has passed its 403
// means nothing else: a person who has yet to set up a factor is refused there. False: the step-up was cancelled
async function admitted(link: string): Promise<boolean> {
	if (!(await refused(link))) return true;
	if (!(await requestStepUp())) return false;
	if (await refused(link)) throw new ConnectError('', Code.PermissionDenied);
	return true;
}

function save(link: string) {
	const a = document.createElement('a');
	a.href = link;
	a.download = '';
	a.click();
}
