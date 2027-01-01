// What an organization set up before its plan lost a function can still be seen and removed, nothing else. A menu
// item of such a function (NavItem.leftover) stays while something is left of its page.
import { Code, ConnectError } from '@connectrpc/connect';
import { roleName, visible } from '#lib/features.js';
import { navItems } from '#lib/ext/nav.js';
import type { GetSessionResponse } from '#lib/gen/werbot/v1/auth_pb.js';
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';
import type { NavItem } from './nav.js';

type Features = Pick<GetFeaturesResponse, 'features' | 'planState' | 'status'>;
/** Who looks at the menu. */
export type Viewer = { user: string; org: string; role: string };

/** The viewer of a session. */
export function viewerOf(session: GetSessionResponse): Viewer {
	return { user: session.user?.id ?? '', org: session.organization?.id ?? '', role: roleName(session.role) };
}

/**
 * Whether what is left may be asked: with a license and a plan (without a plan the license decides alone), by an owner
 * or admin, or by anyone when it is their own.
 */
export function mayAsk(f: Features, role: string, own = false): boolean {
	return !!f.planState && f.status !== 'none' && (own || role === 'owner' || role === 'admin');
}

/** The menu item of the page at href that may have something left. */
export function leftoverItem(href: string): NavItem | undefined {
	return navItems.find((i) => i.href === href && i.leftover);
}

// the items of lacking functions that would show once something turns out to be left
const candidates = (f: Features, role: string): NavItem[] =>
	navItems.filter((i) => i.leftover && mayAsk(f, role, i.ownLeftover) && !visible(i, f, role) && visible({ roles: i.roles }, f, role));

/** The pages that can join the menu of role: their column is theirs whatever is left (nav.pageSection). */
export function mayBeLeft(f: Features, role: string): string[] {
	return candidates(f, role).map((i) => i.href);
}

// a read without an answer by then counts as failed
const ANSWER_MS = 10_000;
// the answers to the questions of one call show together, at the latest after this: the menu moves once
const HOLD_MS = 1_000;

let round = $state(0);
const none = { viewer: '', hrefs: [] as string[] };
// what the answers say, and what the menu shows of it
let latest = none;
let found = $state.raw(none);
let situation = '';
// runs while answers are held back
let holding: ReturnType<typeof setTimeout> | undefined;
// the question in force of each page: an answer to any other one is dropped
const questions = new Map<string, symbol>();

// an answer belongs to who asked: another user, organization or role does not see it
const viewerKey = (v: Viewer) => `${v.user} ${v.org} ${v.role}`;

/** Asks about one page again: something of it was removed, or was about to. */
export function recheckLeftovers(href: string): void {
	questions.delete(href);
	round++;
}

/** Forgets everything: the user signs out. */
export function forgetLeftovers(): void {
	situation = '';
	questions.clear();
	latest = none;
	show();
}

function show(): void {
	clearTimeout(holding);
	holding = undefined;
	found = latest;
}

function keep(viewer: string, href: string, left: boolean): void {
	const others = latest.viewer === viewer ? latest.hrefs.filter((h) => h !== href) : [];
	latest = { viewer, hrefs: left ? [...others, href] : others };
	if (!holding) found = latest;
}

const inTime = <T>(answer: Promise<T>): Promise<T> =>
	new Promise((resolve, reject) => {
		const timer = setTimeout(() => reject(new Error('no answer')), ANSWER_MS);
		answer.then(resolve, reject).finally(() => clearTimeout(timer));
	});

// Each page is asked on its own, so that one read never hides another entry. Only a refusal says that nothing is left
// to see; after any other failure the old entry stays and the page is asked again at the next call. No toast.
async function ask(viewer: string, item: NavItem): Promise<void> {
	const question = Symbol();
	questions.set(item.href, question);
	try {
		const list = await inTime(item.leftover!());
		if (questions.get(item.href) === question) keep(viewer, item.href, list.length > 0);
	} catch (e) {
		if (questions.get(item.href) !== question) return;
		if (ConnectError.from(e).code === Code.PermissionDenied) keep(viewer, item.href, false);
		else questions.delete(item.href);
	}
}

/**
 * Asks what is left: each page once per user, organization, role, license and plan, again after recheckLeftovers and after a
 * failure. Call it in an effect that also runs on a change of the page.
 */
export function askLeftovers(v: Viewer, f: Features): void {
	void round; // the effect runs again after a removal
	const now = [viewerKey(v), f.status, f.planState, f.features.join()].join(' ');
	if (now !== situation) {
		situation = now;
		questions.clear();
	}
	const asked = candidates(f, v.role)
		.filter((item) => !questions.has(item.href))
		.map((item) => ask(viewerKey(v), item));
	if (!asked.length) return;
	clearTimeout(holding);
	const mine = (holding = setTimeout(show, HOLD_MS));
	Promise.all(asked).then(() => holding === mine && show());
}

/** The pages with something left, as found for v, among those that may still be asked. */
export function leftHrefs(v: Viewer, f: Features): string[] {
	const may = mayBeLeft(f, v.role);
	return found.viewer === viewerKey(v) ? found.hrefs.filter((h) => may.includes(h)) : [];
}
