// The state of the export section and what its actions do.
import { Code, ConnectError } from '@connectrpc/connect';
import { timestampMs, type Timestamp } from '@bufbuild/protobuf/wkt';
import { toast } from '#lib/ui/index.js';
import { members, orgExports } from '#lib/api.js';
import { failToast } from '#lib/errors.js';
import { fmt } from '#lib/format.js';
import type { OrgExport } from '#lib/gen/werbot/v1/organization_pb.js';
import { exportLink, isRunning, nextExport, startRefused } from '#lib/orgdata/exports.js';
import { m } from '#lib/paraglide/messages.js';
import { requestStepUp } from '#lib/stepup.svelte.js';

const POLL_MS = 10_000;
// an answer without a time leaves only the clock of the browser, and one far behind would wait longer than a timer can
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

	private running = $derived(this.list.some(isRunning));
	private opened = false;
	// the question in force: an answer to an older one is dropped
	private turn = 0;
	private timer?: ReturnType<typeof setTimeout>;
	// how far the clock of the browser is ahead of the server, whose day counts
	private ahead = 0;

	/** Why no export can be started now; '' when one can. */
	get closed(): string {
		if (this.running) return m.orgdata_export_one_at_a_time();
		return this.next ? m.orgdata_export_next({ time: fmt(this.next) }) : '';
	}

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
			const { exports } = await orgExports.listExports({}, { onHeader: (h) => (this.ahead = Date.now() - (Date.parse(h.get('date') ?? '') || Date.now())) });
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
		const now = Date.now() - this.ahead;
		this.next = nextExport(this.list, now);
		const pause = this.running ? POLL_MS : this.next && Math.min(timestampMs(this.next) - now, LONGEST_MS);
		if (this.opened && pause) this.timer = setTimeout(() => this.read(() => {}), pause);
	}

	// a failed load toasts and swaps the list for LoadFailed until a reload succeeds
	load = () => this.read((e) => ((this.failed = true), failToast(e)));

	// Asks before the dialog opens: another owner may have made an export since the last answer, which the new one can
	// replace, and the dialog has to warn of it
	askStart = async () => {
		this.busy = true;
		await this.load();
		this.busy = false;
		if (this.failed) return;
		if (this.closed) toast({ text: this.closed });
		else this.asking = true;
	};

	start = async () => {
		this.asking = false;
		this.busy = true;
		try {
			await orgExports.startExport({});
			toast({ tone: 'success', text: m.orgdata_export_started() });
		} catch (e) {
			// another owner was first: no error
			const text = startRefused(e);
			if (text) toast({ text });
			else failToast(e);
		}
		await this.load();
		this.busy = false;
	};

	// The link answers a refusal with plain text or nothing, so the page asks before it starts it. The server wants a
	// fresh second factor for each download; once GetExport has passed, 403 means nothing else: a person who has yet to
	// set up a factor is refused there
	download = async (id: string) => {
		if (this.busy) return;
		this.busy = true;
		try {
			const { export: x } = await orgExports.getExport({ id });
			const link = x ? exportLink(x) : '';
			let status = link ? await ask(link) : 404;
			if (status === 403) {
				if (!(await requestStepUp())) return;
				status = await ask(link);
			}
			if (status === 200) save(link);
			else if (status === 404) {
				failToast(m.orgdata_export_gone());
				await this.load();
			} else if (status === 409) {
				// the state of the organization changed since GetExport: the list is read again, so it says how things are
				failToast(new ConnectError('', Code.FailedPrecondition));
				await this.load();
			} else throw new ConnectError('', refusals[status] ?? Code.Unavailable);
		} catch (e) {
			failToast(e);
		} finally {
			this.busy = false;
		}
	};
}

const refusals: Record<number, Code> = { 401: Code.Unauthenticated, 403: Code.PermissionDenied };

/** The status that a download would begin with; HEAD starts none. */
const ask = async (link: string) => (await fetch(link, { method: 'HEAD', credentials: 'same-origin' })).status;

function save(link: string) {
	const a = document.createElement('a');
	a.href = link;
	a.download = '';
	a.click();
}
