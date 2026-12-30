import { expect, test } from 'vitest';
import { connectorTypes } from './connectors';

test('capabilities are not shown as connector types', () => {
	expect(connectorTypes(['postgres', 'session-recheck', 'ssh', 'ssh-hostcert', 'ssh-relay'])).toEqual(['postgres', 'ssh']);
	expect(connectorTypes(['session-recheck', 'ssh-hostcert', 'ssh-relay'])).toEqual([]);
	expect(connectorTypes([])).toEqual([]);
});
