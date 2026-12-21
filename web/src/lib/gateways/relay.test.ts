import { expect, test } from 'vitest';
import { clientOnly } from './relay';

test('a pool without an SSH address but with a WebSocket or relay URL is reached through the client only', () => {
	expect(clientOnly({ sshAddress: '', wsUrl: 'wss://gw.example.test/v1/ssh', relayUrl: '' })).toBe(true);
	expect(clientOnly({ sshAddress: '', wsUrl: '', relayUrl: 'wss://w.example.test/v1/ssh/p' })).toBe(true);
});

test('an SSH address, or no way in at all, keeps the plain ssh hints', () => {
	expect(clientOnly({ sshAddress: 'gw.example.test:2222', wsUrl: '', relayUrl: 'wss://w.example.test/v1/ssh/p' })).toBe(false);
	expect(clientOnly({ sshAddress: '', wsUrl: '', relayUrl: '' })).toBe(false);
	expect(clientOnly(undefined)).toBe(false);
});
