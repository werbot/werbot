import { durationFromMs, type Duration } from '@bufbuild/protobuf/wkt';
import { spans } from '#lib/format.js';

// d, h, m, s: the first letters of the format.ts spans
const units = spans.map(([unit, size]): [string, number] => [unit[0], size]);
const pattern = /^(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/;

/** "2h", "30m", "1h30m", "14d" → Duration: units d, h, m, s, largest first, each at most once; anything else → null. */
export function parseDuration(s: string): Duration | null {
	const text = s.trim();
	const match = pattern.exec(text);
	if (!text || !match) return null;
	const seconds = units.reduce((sum, [, size], i) => sum + Number(match[i + 1] ?? 0) * size, 0);
	return durationFromMs(seconds * 1000);
}

/** Duration → "2h", "1h30m", "14d"; unset → "". Sub-second parts are dropped. */
export function formatDuration(d?: Duration): string {
	if (!d) return '';
	let rest = Number(d.seconds);
	const out = units.map(([unit, size]) => {
		const n = Math.floor(rest / size);
		rest -= n * size;
		return n ? `${n}${unit}` : '';
	});
	return out.join('') || '0s';
}

const DAY = 86400;

/** Whole days ("30") → Duration; empty → 0s (keep forever); anything else, 0 included → null. */
export function parseDays(s: string): Duration | null {
	const text = s.trim();
	if (!text) return durationFromMs(0);
	const n = /^\d+$/.test(text) ? Number(text) : 0;
	return n >= 1 && Number.isSafeInteger(n * DAY) ? durationFromMs(n * DAY * 1000) : null;
}

/** Duration → days ("30", "1.5" for a span set through the API); unset or 0 → "". */
export function formatDays(d?: Duration): string {
	const seconds = Number(d?.seconds ?? 0);
	return seconds ? String(+(seconds / DAY).toFixed(2)) : '';
}
