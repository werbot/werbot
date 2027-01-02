// A banner that may be put away stays hidden on this browser until the next day of its clock. It is known by its
// text, so a banner that says something else (another date) shows at once.
const KEY = 'werbot.banner-hidden';
const stamp = (text: string, now: Date) => `${now.toDateString()} ${text}`;

// a browser may refuse its storage: the banner then stays hidden only as long as the page does
function stored(): string | null {
	try {
		return localStorage.getItem(KEY);
	} catch {
		return null;
	}
}

let hidden = $state(stored());

export const isHidden = (text: string, now = new Date()) => hidden === stamp(text, now);

export function hide(text: string, now = new Date()): void {
	hidden = stamp(text, now);
	try {
		localStorage.setItem(KEY, hidden);
	} catch {
		// hidden for this page all the same
	}
}
