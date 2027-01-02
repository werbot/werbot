import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { expect, test, vi } from 'vitest';
import { GatewaySchema } from '#lib/gen/werbot/v1/gateway_pb.js';
import PoolsCard from './PoolsCard.svelte';

vi.mock('$app/state', () => ({ page: { data: { session: { role: 0 } } } }));

test('the card names the types of a pool for a person', () => {
	const pool = create(GatewaySchema, { id: 'p1', name: 'local', connectors: ['ssh', 'postgres', 'ssh-relay'] });
	const { body } = render(PoolsCard, { props: { pools: { state: 'ok', value: [pool] } } });
	// the markers of the server render out of the way
	const html = body.replace(/<!--.*?-->/g, '');
	expect(html).toContain('>SSH<');
	expect(html).toContain('>PostgreSQL<');
	expect(html).not.toContain('>postgres<');
});
