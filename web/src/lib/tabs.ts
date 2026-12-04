import type { TabOption } from '#lib/ui/index.js';

/**
 * Tabs as links on base: the first tab is base itself, every other one
 * base?tab=<value>. An option that already has an href (a tab with its own
 * route) keeps it.
 */
export function tabLinks(base: string, options: TabOption[]): TabOption[] {
	return options.map((o, i) => ({ ...o, href: o.href ?? (i === 0 ? base : `${base}?tab=${encodeURIComponent(o.value)}`) }));
}

/** The tab that ?tab= of url names when it is one of options, else the first one. */
export function activeTab(url: { searchParams: { get(name: string): string | null } }, options: TabOption[]): string {
	const v = url.searchParams.get('tab');
	return options.find((o) => o.value === v)?.value ?? options[0]?.value ?? '';
}
