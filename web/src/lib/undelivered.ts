import type { Interceptor } from '@connectrpc/connect';
import { invalidate } from '$app/navigation';
import { page } from '$app/state';
import { m } from '#lib/paraglide/messages.js';
import { toastInstead } from '#lib/ui/index.js';

/**
 * A held server stores a change and says with a header that the gateways on other hosts do not have it. The page takes
 * the answer for a success, so the warning stands in the place of its message, or alone where a page has none. A page
 * from before the stop learns of it here, so the layout asks again and shows its banner.
 */
export function undeliveredInterceptor(): Interceptor {
	return (next) => async (req) => {
		const res = await next(req);
		if (res.header.has('Werbot-Not-Delivered')) {
			toastInstead({ tone: 'warning', text: m.toast_undelivered() });
			if (!page.data.features?.outbound?.stopped) void invalidate('app:features');
		}
		return res;
	};
}
