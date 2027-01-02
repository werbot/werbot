import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import { afterEach, expect, test, vi } from 'vitest';
import { ago, elapsed, fmt, fmtDay, fmtShort } from './format';

// an app language that is not that of the machine, so that the two cannot be mistaken
const app = vi.hoisted(() => ({ locale: 'de' }));
vi.mock('#lib/paraglide/runtime.js', () => ({ getLocale: () => app.locale }));

const now = Date.UTC(2026, 10, 19, 12, 0, 0);
const at = (ms: number) => timestampFromMs(now + ms);
const sec = 1000;
const min = 60 * sec;
const hour = 60 * min;
const day = 24 * hour;

test('ago picks the largest whole unit before now', () => {
	expect(ago(at(0), now, 'en')).toBe('now');
	expect(ago(at(-42 * sec), now, 'en')).toBe('42 seconds ago');
	expect(ago(at(-59.6 * sec), now, 'en')).toBe('59 seconds ago');
	expect(ago(at(-5 * min), now, 'en')).toBe('5 minutes ago');
	expect(ago(at(-3 * hour), now, 'en')).toBe('3 hours ago');
	expect(ago(at(-day), now, 'en')).toBe('1 day ago');
	expect(ago(at(-36 * hour), now, 'en')).toBe('1 day ago');
	expect(ago(at(-40 * day), now, 'en')).toBe('1 month ago');
	expect(ago(at(-364 * day), now, 'en')).toBe('1 year ago');
	expect(ago(at(-800 * day), now, 'en')).toBe('2 years ago');
});

test('ago of a future time is now', () => {
	expect(ago(at(2 * sec), now, 'en')).toBe('now');
});

test('ago of a missing time is a dash', () => {
	expect(ago(undefined, now, 'en')).toBe('—');
});

test('elapsed shows the two largest units of a span', () => {
	expect(elapsed(at(0), at(42 * sec), 'en')).toBe('42s');
	expect(elapsed(at(0), at(3 * min + 12 * sec), 'en')).toBe('3m 12s');
	expect(elapsed(at(0), at(hour + 5 * min + 30 * sec), 'en')).toBe('1h 5m');
	expect(elapsed(at(0), at(2 * hour), 'en')).toBe('2h');
	expect(elapsed(at(0), at(2 * day + 3 * hour), 'en')).toBe('2d 3h');
	expect(elapsed(at(0), at(0), 'en')).toBe('0s');
});

test('elapsed without both ends is a dash', () => {
	expect(elapsed(at(0), undefined, 'en')).toBe('—');
	expect(elapsed(undefined, at(0), 'en')).toBe('—');
});

test('fmtDay names the month', () => {
	expect(fmtDay(timestampFromMs(Date.UTC(2026, 3, 11, 12)), 'en')).toBe('Apr 11, 2026');
	expect(fmtDay(undefined)).toBe('—');
});

test('fmtDay in a time zone picks the day there', () => {
	// 2027-01-31 23:30 UTC is already Feb 1 in Tokyo; host time zone does not matter
	const lateUTC = timestampFromMs(Date.UTC(2027, 0, 31, 23, 30));
	expect(fmtDay(lateUTC, 'en', 'UTC')).toBe('Jan 31, 2027');
	expect(fmtDay(lateUTC, 'en', 'Asia/Tokyo')).toBe('Feb 1, 2027');
	expect(fmtDay(timestampFromMs(Date.UTC(2027, 1, 1, 0, 30)), 'en', 'UTC')).toBe('Feb 1, 2027');
});

test('dates with a time follow the locale of the app, as the days do', () => {
	const ts = timestampFromMs(Date.UTC(2026, 3, 11, 12));
	const date = new Date(Date.UTC(2026, 3, 11, 12));
	expect(fmt(ts)).toBe(date.toLocaleString('de', { dateStyle: 'medium', timeStyle: 'medium' }));
	expect(fmtShort(ts)).toBe(date.toLocaleString('de', { dateStyle: 'medium', timeStyle: 'short' }));
	expect(fmtDay(ts)).toBe('11. Apr. 2026');
});

afterEach(() => {
	app.locale = 'de';
	vi.unstubAllEnvs();
});

test('a date with a time names its month, as a day does', () => {
	app.locale = 'en';
	vi.stubEnv('TZ', 'UTC');
	const ms = Date.UTC(2026, 3, 11, 12);
	// ICU versions differ in the kind of space before AM and PM
	const plain = (text: string) => text.replace(/\s/g, ' ');
	// a time of the server and one the browser already reads as a date
	for (const at of [timestampFromMs(ms), new Date(ms)]) {
		expect(plain(fmt(at))).toBe('Apr 11, 2026, 12:00:00 PM');
		expect(plain(fmtShort(at))).toBe('Apr 11, 2026, 12:00 PM');
	}
	expect(fmt(undefined)).toBe('—');
	expect(fmtShort(undefined)).toBe('—');
});
