import { expect, test } from 'vitest';
import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
import { outdated, versionTone } from './versions';

const pool = (name: string, instances: { id: string; hostname: string; version: string; versionStatus: string }[]) => ({ name, instances }) as unknown as Gateway;

test('only a deprecated or unsupported version gets a tone', () => {
	expect(versionTone('unsupported')).toBe('alert');
	expect(versionTone('deprecated')).toBe('upcoming');
	expect(versionTone('ok')).toBeUndefined();
	expect(versionTone('')).toBeUndefined();
});

test('outdated lists the refused instances before the deprecated ones, with their pool and last version', () => {
	const pools = [
		pool('a', [
			{ id: 'i1', hostname: 'a1', version: '1.2.0', versionStatus: 'deprecated' },
			{ id: 'i2', hostname: 'a2', version: '1.5.0', versionStatus: 'ok' }
		]),
		pool('b', [{ id: 'i3', hostname: 'b1', version: '1.0.1', versionStatus: 'unsupported' }])
	];
	expect(outdated(pools)).toEqual([
		{ id: 'i3', pool: 'b', host: 'b1', version: '1.0.1', status: 'unsupported' },
		{ id: 'i1', pool: 'a', host: 'a1', version: '1.2.0', status: 'deprecated' }
	]);
});

test('outdated is empty without pools, instances or a status', () => {
	expect(outdated([])).toEqual([]);
	expect(outdated([pool('a', [])])).toEqual([]);
	expect(outdated([pool('a', [{ id: 'i4', hostname: 'x', version: '', versionStatus: '' }])])).toEqual([]);
});
