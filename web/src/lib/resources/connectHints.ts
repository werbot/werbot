import { m } from '#lib/paraglide/messages.js';

type Args = {
	login: string;
	resource: string;
	type: string;
	/** the connector kinds of the resource's type */
	kinds: string[];
	/** the resource accepts streams (an ssh resource without port forwarding does not) */
	stream: boolean;
	/** the pool has only a WebSocket URL, no ssh host */
	wsOnly: boolean;
	/** the session is one of support */
	support: boolean;
};

/** The connect commands by connector kinds. A site gets only werbot connect: a plain ssh -L port lacks the local session token it adds. */
export function connectHints({ login, resource, type, kinds, stream, wsOnly, support }: Args): string[] {
	// kubectl reaches a cluster through the kubeconfig this writes; a forward or a plain port has no token. Support gets none
	if (type === 'kubernetes') return support ? [] : [`werbot kube login ${resource}`];
	const args = { login, resource };
	const terminal = kinds.includes('terminal') || kinds.includes('exec');
	const connect = stream || kinds.includes('datagram');
	if (wsOnly) return [...(terminal ? [m.resources_connect_hint_ws_ssh(args)] : []), ...(connect ? [m.resources_connect_hint_ws_connect(args)] : [])];
	return [
		...(terminal ? [m.resources_connect_hint_terminal(args)] : []),
		...(stream && type !== 'site' ? [m.resources_connect_hint_stream(args)] : []),
		...(connect ? [m.resources_connect_hint_connect(args)] : []),
		...(type === 'ssh' ? [m.resources_connect_hint_sftp(args), m.resources_connect_hint_scp(args)] : [])
	];
}
