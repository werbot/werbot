import { expect, test } from 'vitest';
import { connectorTypes } from './connectors';

test('capabilities are not shown as connector types', () => {
	expect(connectorTypes(['postgres', 'ssh', 'ssh-hostcert'])).toEqual(['postgres', 'ssh']);
	expect(connectorTypes(['ssh-hostcert'])).toEqual([]);
	expect(connectorTypes([])).toEqual([]);
});
