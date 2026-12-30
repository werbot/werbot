import { expect, test } from 'vitest';
import { connectHints } from './connectHints';

const args = { login: 'alice', resource: 'db1', support: false };

test('a stream resource shows both the ssh forward and werbot connect', () => {
	expect(connectHints({ ...args, type: 'tcp', kinds: ['stream'], stream: true, wsOnly: false })).toEqual([
		'ssh -L <port>:db1:<port> alice+db1@<gateway-host>',
		'werbot connect --gateway <gateway-host> --login alice db1'
	]);
});

test('a site shows only werbot connect: a plain forward lacks the local session token', () => {
	expect(connectHints({ ...args, type: 'site', kinds: ['http', 'stream'], stream: true, wsOnly: false })).toEqual([
		'werbot connect --gateway <gateway-host> --login alice db1'
	]);
});

test('a terminal resource shows ssh; a websocket-only pool shows the werbot commands', () => {
	expect(connectHints({ ...args, type: 'telnet', kinds: ['terminal'], stream: false, wsOnly: false })).toEqual(['ssh alice+db1@<gateway-host>']);
	expect(connectHints({ ...args, type: 'ssh', kinds: ['terminal', 'stream'], stream: true, wsOnly: true })).toEqual(['werbot ssh db1', 'werbot connect db1']);
});

test('an ssh resource adds sftp and scp', () => {
	expect(connectHints({ ...args, type: 'ssh', kinds: ['terminal'], stream: false, wsOnly: false })).toHaveLength(3);
});

test('a kubernetes resource shows only werbot kube login: kubectl needs its kubeconfig', () => {
	for (const wsOnly of [false, true])
		expect(connectHints({ ...args, type: 'kubernetes', kinds: ['http', 'stream'], stream: true, wsOnly })).toEqual(['werbot kube login db1']);
});

test('support gets no command for a cluster: the server gives it no token', () => {
	expect(connectHints({ ...args, support: true, type: 'kubernetes', kinds: ['http', 'stream'], stream: true, wsOnly: false })).toEqual([]);
	expect(connectHints({ ...args, support: true, type: 'telnet', kinds: ['terminal'], stream: false, wsOnly: false })).toHaveLength(1);
});
