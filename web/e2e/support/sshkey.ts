import { createHash, generateKeyPairSync, sign, type KeyObject } from 'node:crypto';

// SSH wire string: uint32 length, then the bytes.
function sshString(b: Buffer): Buffer {
	const len = Buffer.alloc(4);
	len.writeUInt32BE(b.length);
	return Buffer.concat([len, b]);
}

const ED25519 = Buffer.from('ssh-ed25519');

export interface HostKey {
	/** authorized_keys line of the public key */
	line: string;
	/** ssh wire form of the public key */
	wire: Buffer;
	privateKey: KeyObject;
}

// ed25519HostKey is a fresh host key pair for the Playwright seed.
export function ed25519HostKey(): HostKey {
	const { publicKey, privateKey } = generateKeyPairSync('ed25519');
	const raw = Buffer.from(publicKey.export({ format: 'jwk' }).x!, 'base64url');
	const wire = Buffer.concat([sshString(ED25519), sshString(raw)]);
	return { line: `ssh-ed25519 ${wire.toString('base64')}`, wire, privateKey };
}

// enrollSignature is the ssh wire signature of sshca.EnrollPayload
// (internal/platform/sshca/enroll.go) by the host key, base64 for the JSON codec.
export function enrollSignature(key: HostKey, token: string, hostname: string, principals: string[]): string {
	const head = `werbot-host-enroll@werbot.com\x00${createHash('sha256').update(token).digest('hex')}\x00${hostname}\x00${principals.join(',')}\x00`;
	const sig = sign(null, Buffer.concat([Buffer.from(head), key.wire]), key.privateKey);
	return Buffer.concat([sshString(ED25519), sshString(sig)]).toString('base64');
}
