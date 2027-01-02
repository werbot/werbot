import type { MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { SessionSchema, SessionServiceGetSessionResponseSchema } from '../src/lib/gen/werbot/v1/session_pb';
import { loginAsOwner } from './support/auth';
import { answer } from './support/rpc';
import { shot } from './support/screens';

// a gateway that stops before it wrote everything cannot be had on demand: the answers of a server that has such a session
test('a recording without its end says that a part may be missing and why', async ({ page }) => {
	await loginAsOwner(page);
	const at = Date.now() - 600_000;
	const lost = { id: '019d0000-0000-7000-8000-000000000030', userLogin: 'alice', resourceName: 'lost', startedAt: timestampFromMs(at), endedAt: timestampFromMs(at + 60_000), endReason: 'gateway_lost' };
	const whole = { chunks: 2, bytes: 100n, finished: true, endUnknown: true };
	let session: MessageInitShape<typeof SessionSchema> = { ...lost, kind: 'terminal', recordFormat: 'asciicast', recording: whole };
	await answer(page, '**/werbot.v1.SessionService/GetSession', SessionServiceGetSessionResponseSchema, () => ({ session }));
	const headers = { 'X-Werbot-Recording-Verified': 'true' };
	await page.route('**/api/recordings/*.cast', (r) => r.fulfill({ headers, body: '{"version":2,"width":80,"height":24}\n[0.1,"o","$ make deploy\\r\\n"]\n' }));
	await page.route('**/api/recordings/*.querylog', (r) => r.fulfill({ headers, body: '{"t":0.1,"kind":"query","sql":"SELECT 1","decision":"allow"}\n' }));
	const mark = page.getByText(en.sessions_recording_end_unknown);
	const url = `/activity/sessions/${lost.id}`;

	await page.goto(url);
	await expect(page.getByText(en.sessions_recording_verified)).toBeVisible(); // the chain of what arrived is whole
	await expect(mark).toBeVisible();
	await shot(page, 'screens/sessions/end-unknown-terminal.png');

	session = { ...lost, kind: 'stream', recordFormat: 'querylog', recording: whole };
	await page.goto(url);
	await expect(page.getByText('SELECT 1')).toBeVisible();
	await expect(page.getByText(en.sessions_recording_verified)).toBeVisible();
	await expect(mark).toBeVisible();
	await shot(page, 'screens/sessions/end-unknown-querylog.png');

	session = { ...lost, kind: 'terminal', recording: { endUnknown: true } };
	await page.goto(url);
	await expect(page.getByText(en.sessions_recording_none_end_unknown)).toBeVisible(); // all of it can be lost
	await expect(page.getByText(en.sessions_recording_none, { exact: true })).toHaveCount(0);
	await expect(mark).toHaveCount(0);
	await shot(page, 'screens/sessions/end-unknown-no-recording.png');

	const unkept = { ...lost, kind: 'terminal', endReason: 'recording_unavailable' };
	session = { ...unkept, recordFormat: 'asciicast', recording: whole };
	await page.goto(url);
	await expect(page.getByText(en.sessions_recording_verified)).toBeVisible();
	await expect(page.getByText(en.sessions_recording_unkept)).toBeVisible();
	await expect(mark).toHaveCount(0); // the gateway did report the end
	await shot(page, 'screens/sessions/recording-unkept.png');

	session = { ...unkept, recording: { endUnknown: true } };
	await page.goto(url);
	await expect(page.getByText(en.sessions_recording_none_unkept)).toBeVisible();
	await expect(page.getByText(en.sessions_recording_none, { exact: true })).toHaveCount(0);

	session = { ...lost, kind: 'terminal', endReason: 'closed', recording: {} };
	await page.goto(url);
	await expect(page.getByText(en.sessions_recording_none, { exact: true })).toBeVisible();
	await expect(page.getByText(en.sessions_recording_none_end_unknown)).toHaveCount(0);

	session = { ...lost, kind: 'terminal', endReason: 'closed', recordFormat: 'asciicast', recording: { ...whole, endUnknown: false } };
	await page.goto(url);
	await expect(page.getByText(en.sessions_recording_verified)).toBeVisible();
	await expect(mark).toHaveCount(0);
});
