import type { GetSessionResponse } from '#lib/gen/werbot/v1/auth_pb.js';
import { supportBanners } from '#lib/support-access.js';

/** How often at most the server is asked about an access that is over by the local clock and that it still names. */
const AGAIN = 60_000;
/** The longest wait of a browser timer; a longer one fires at once. */
const LONGEST = 2 ** 31 - 1;

/**
 * The support banners of the session. The server decides what goes on, so the clock of the browser hides nothing: when
 * the end of an access has come by it, ask loads the session again and its answer shows.
 */
export function liveBanners(
	session: () => Pick<GetSessionResponse, 'supportAccess'>,
	ask: () => Promise<Pick<GetSessionResponse, 'supportAccess'>>
) {
	// an answer of ask holds until the layout loads the session again
	let current = $derived(session());
	const list = $derived(supportBanners(current));
	let asked = 0;
	let sent = 0;
	let taken = 0;
	$effect(() => {
		if (list.length === 0) return;
		let timer: ReturnType<typeof setTimeout>;
		const again = () => {
			asked = Date.now();
			const loaded = session();
			const question = ++sent;
			ask().then(
				(s) => {
					// an answer that comes late is older than a later one and than a session that the layout loaded meanwhile
					if (question < taken || session() !== loaded) return;
					taken = question;
					current = s;
				},
				// a failed question keeps the banners: the next one is on its way
				() => {}
			);
			timer = setTimeout(again, AGAIN);
		};
		const wait = Math.max(list[0].expires - Date.now(), asked + AGAIN - Date.now(), 0);
		timer = setTimeout(again, Math.min(wait, LONGEST));
		return () => clearTimeout(timer);
	});
	return {
		get list() {
			return list;
		}
	};
}
