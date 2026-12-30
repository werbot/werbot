// Ending the caller's own access, and taking back the own pending request.
import { goto } from '$app/navigation';
import { Code, ConnectError } from '@connectrpc/connect';
import { toast } from '#lib/ui/index.js';
import { supportAccess } from '#lib/api.js';
import { failToast } from '#lib/errors.js';
import { m } from '#lib/paraglide/messages.js';

/**
 * Ends the caller's own access, or takes back the own pending request: the status that the server answers with.
 * 'signedout' for a 401, which says nothing about the access: the session may have ended without it. A refusal is a
 * toast.
 */
export async function endAccess(id: string): Promise<{ status: string } | 'signedout' | 'failed'> {
	try {
		const { request } = await supportAccess.endAccess({ id });
		return { status: request?.status ?? '' };
	} catch (e) {
		if (ConnectError.from(e).code === Code.Unauthenticated) return 'signedout';
		failToast(e);
		return 'failed';
	}
}

/** The button of the own banner: off while the call runs; the session is that access, so the sign-in follows. */
export class OwnEnd {
	busy = $state(false);

	/** msp: the access is one of an MSP admin, whose requests stand on another page */
	end = async (id: string, msp = false) => {
		this.busy = true;
		const out = await endAccess(id);
		// stays until it is closed: the person has to look, the access may go on
		if (out === 'signedout') toast({ tone: 'alert', text: msp ? m.support_access_msp_signed_out() : m.support_access_signed_out(), duration: 0 });
		if (out !== 'failed') await goto('/login');
		this.busy = false;
	};
}
