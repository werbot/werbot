/** The bytes a credential save sends: ssh_ca none, basic the JSON object the server parses, any other kind the text as typed. */
export function credentialBytes(kind: string, value: string, username = ''): Uint8Array {
	if (kind === 'ssh_ca') return new Uint8Array();
	return new TextEncoder().encode(kind === 'basic' ? JSON.stringify({ username, password: value }) : value);
}
