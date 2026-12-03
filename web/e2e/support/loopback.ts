import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';

// trap stands in for a client's loopback listener and resolves with the callback query.
export async function trap() {
	let hit!: (q: URLSearchParams) => void;
	const query = new Promise<URLSearchParams>((r) => (hit = r));
	const srv = createServer((req, res) => {
		hit(new URL(req.url ?? '/', 'http://127.0.0.1').searchParams);
		res.end('ok');
	});
	await new Promise<void>((r) => srv.listen(0, '127.0.0.1', r));
	const { port } = srv.address() as AddressInfo;
	return { uri: `http://127.0.0.1:${port}/callback`, query, close: () => srv.close() };
}
