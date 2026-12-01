import { createServer, type IncomingHttpHeaders } from 'node:http';
import type { AddressInfo } from 'node:net';

export interface Delivery {
	headers: IncomingHttpHeaders;
	body: string;
}

// receiver stands in for an audit export webhook on loopback (plain http is
// allowed only there): it answers 204 and keeps every delivery, unlike
// loopback.ts's trap, which resolves once.
export async function receiver() {
	const deliveries: Delivery[] = [];
	const srv = createServer((req, res) => {
		const chunks: Buffer[] = [];
		req.on('data', (c: Buffer) => chunks.push(c));
		req.on('end', () => {
			deliveries.push({ headers: req.headers, body: Buffer.concat(chunks).toString() });
			res.statusCode = 204;
			res.end();
		});
	});
	await new Promise<void>((r) => srv.listen(0, '127.0.0.1', r));
	const { port } = srv.address() as AddressInfo;
	return { url: `http://127.0.0.1:${port}/hook`, deliveries, close: () => srv.close() };
}
