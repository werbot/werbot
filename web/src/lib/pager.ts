/** Rows per page of the paged lists (sessions, audit); the server default too. */
export const PAGE_SIZE = 50;

type Url = { searchParams: { get(name: string): string | null } };

/** The 1-based page in the ?page= parameter; anything else is page 1. */
export function pageParam(url: Url): number {
	const n = Number(url.searchParams.get('page'));
	return Number.isInteger(n) && n > 1 ? n : 1;
}

/** The link to page n of url: the other parameters stay, page 1 drops the parameter. */
export function pageHref(url: { href: string }, n: number): string {
	const u = new URL(url.href);
	if (n > 1) u.searchParams.set('page', String(n));
	else u.searchParams.delete('page');
	return u.pathname + u.search;
}

/** The last page to offer on page current: from the server's total, or, when the server gives none, its next page (0: current is the last). */
export function lastPage({ total, next, size = PAGE_SIZE }: { total?: number; next?: number; size?: number }, current: number): number {
	return total === undefined ? Math.max(current, next ?? 0) : Math.max(1, Math.ceil(total / size));
}

/**
 * The page buttons for page current of last: the first, the last and the
 * neighbors of current, 0 for a gap. A gap never hides a single page.
 */
export function pageItems(current: number, last: number): number[] {
	const from = Math.max(1, Math.min(current - 1, last - 4));
	const to = Math.min(last, Math.max(current + 1, 5));
	const out: number[] = [];
	for (let n = 1; n <= last; n++) {
		if (n === 1 || n === last || (n >= from && n <= to)) out.push(n);
		else if (out.at(-1) !== 0) out.push(0);
	}
	// a gap of one page shows that page instead
	return out.map((n, i) => (n === 0 && out[i + 1] - out[i - 1] === 2 ? out[i - 1] + 1 : n));
}
