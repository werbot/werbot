// A server that is held: it answers, but nothing leaves it by itself until its operator confirms the installation.
import { timestampFromDate, timestampMs } from '@bufbuild/protobuf/wkt';
import { elapsed } from '#lib/format.js';
import type { GatewayReturn, Outbound } from '#lib/gen/werbot/v1/system_pb.js';
import { m } from '#lib/paraglide/messages.js';

/** How often a page that is open asks whether the server still waits. */
const AGAIN = 60_000;

/** How long the gateways on other hosts can come back by themselves, and what is lost after it. */
export function gatewayLine(g: GatewayReturn, now: Date): string {
	if (g.hostChanged) return m.gateways_held_host();
	if (!g.until || timestampMs(g.until) <= now.getTime()) return m.gateways_held_ended();
	return `${m.gateways_held_until({ time: elapsed(timestampFromDate(now), g.until) })} ${m.gateways_held_lost()}`;
}

/** The lines of the banner, none for a server that acts. The server sends gateways only to who may see that part. */
export function heldLines(o: Outbound | undefined, now: Date): string[] {
	if (!o?.stopped) return [];
	return [m.banner_held(), ...(o.gateways ? [m.banner_held_revoked(), gatewayLine(o.gateways, now)] : [])];
}

/** The command that an instance admin with this email gives the operator; an unusual email is quoted for the shell. */
export function confirmCommand(email: string): string {
	const word = /^[\w.+@-]+$/.test(email) ? email : `'${email.replaceAll("'", "'\\''")}'`;
	return `werbot-server installation confirm --by ${word}`;
}

/**
 * What the server says about itself, asked again while it is stopped, so the banner goes without a reload. over runs
 * once it acts. A question that fails changes nothing.
 */
export function liveOutbound(loaded: () => Outbound | undefined, ask: () => Promise<Outbound | undefined>, over: () => void) {
	// an answer of ask holds until the layout loads the features again
	let current = $derived(loaded());
	const stopped = $derived(current?.stopped ?? false);
	$effect(() => {
		if (!stopped) return;
		const again = async () => {
			const before = loaded();
			let answer: Outbound | undefined;
			try {
				answer = await ask();
			} catch {
				return;
			}
			if (loaded() !== before) return; // the layout loaded meanwhile, maybe for another organization
			current = answer;
			if (!answer?.stopped) over();
		};
		const timer = setInterval(again, AGAIN);
		return () => clearInterval(timer);
	});
	return {
		get current() {
			return current;
		}
	};
}
