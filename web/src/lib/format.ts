import { timestampDate, timestampMs } from '@bufbuild/protobuf/wkt';
import type { Timestamp } from '@bufbuild/protobuf/wkt';
import { getLocale } from '#lib/paraglide/runtime.js';

// a date with a time, its month as a word like in fmtDay: 4/11/26 reads two ways
function dated(at: Timestamp | Date | undefined, timeStyle: 'medium' | 'short'): string {
	if (!at) return '—';
	return (at instanceof Date ? at : timestampDate(at)).toLocaleString(getLocale(), { dateStyle: 'medium', timeStyle });
}

/** "Apr 11, 2026, 12:00:00 PM" */
export const fmt = (at?: Timestamp | Date) => dated(at, 'medium');

/**
 * "Apr 11, 2026": a day with the month as a word, never ambiguous like 04/11/2026.
 * The day is the one in timeZone ('UTC' for UTC days such as license dates), by default the browser's.
 */
export function fmtDay(ts?: Timestamp, locale = getLocale(), timeZone?: string): string {
	return ts ? timestampDate(ts).toLocaleDateString(locale, { day: 'numeric', month: 'short', year: 'numeric', timeZone }) : '—';
}

/** "Apr 11, 2026, 12:00 PM" */
export const fmtShort = (at?: Timestamp | Date) => dated(at, 'short');

const steps: [Intl.RelativeTimeFormatUnit, number][] = [
	['second', 60],
	['minute', 60],
	['hour', 24],
	['day', 30],
	['month', 12],
	['year', Infinity]
];

/** "5 minutes ago": the largest whole unit between ts and now; a future ts (clock skew) is "now". */
export function ago(ts?: Timestamp, now = Date.now(), locale = getLocale()): string {
	if (!ts) return '—';
	let v = Math.min(0, timestampMs(ts) - now) / 1000;
	let i = 0;
	while (Math.abs(v) >= steps[i][1]) v /= steps[i++][1];
	const n = Math.trunc(v);
	// 'auto' only for "now": in larger units it turns 36 hours into "yesterday"
	return new Intl.RelativeTimeFormat(locale, { numeric: n === 0 ? 'auto' : 'always' }).format(n, steps[i][0]);
}

export const spans: [string, number][] = [
	['day', 86400],
	['hour', 3600],
	['minute', 60],
	['second', 1]
];

/** "1h 5m": the two largest units of the span between from and to. */
export function elapsed(from?: Timestamp, to?: Timestamp, locale = getLocale()): string {
	if (!from || !to) return '—';
	let s = Math.max(0, Math.floor((timestampMs(to) - timestampMs(from)) / 1000));
	const counts = spans.map(([, size]) => {
		const n = Math.floor(s / size);
		s -= n * size;
		return n;
	});
	const found = counts.findIndex((n) => n > 0);
	const top = found < 0 ? spans.length - 1 : found;
	const unit = (i: number) => new Intl.NumberFormat(locale, { style: 'unit', unit: spans[i][0], unitDisplay: 'narrow' }).format(counts[i]);
	return counts[top + 1] ? `${unit(top)} ${unit(top + 1)}` : unit(top);
}

export function bytes(n: bigint | number): string {
	let v = Number(n);
	const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
	let i = 0;
	while (v >= 1024 && i < units.length - 1) {
		v /= 1024;
		i++;
	}
	return `${i ? v.toFixed(1) : v} ${units[i]}`;
}
