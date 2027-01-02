import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { expect, test, vi } from 'vitest';
import { AccessibleResourceSchema } from '#lib/gen/werbot/v1/resource_pb.js';
import { Icon, type IconName } from '#lib/ui/index.js';
import AppsCard from './AppsCard.svelte';

vi.mock('$app/state', () => ({ page: { data: { session: { role: 0 } } } }));

const drawing = (name: IconName) => / d="([^"]+)"/.exec(render(Icon, { props: { name } }).body)![1];

// the row of one resource, without the card around it
const row = (type: string) => {
	const value = [create(AccessibleResourceSchema, { id: '1', name: 'one', type })];
	const { body } = render(AppsCard, { props: { accessible: { state: 'ok', value } } });
	return /<ul>.*<\/ul>/s.exec(body)![0];
};

test('a cloud console shows the icon of its cloud, an application the way out', () => {
	expect(row('gcp_console')).toContain(drawing('brands/googlecloud'));
	expect(row('azure_portal')).toContain(drawing('cloud'));
	expect(row('site')).toContain(drawing('external'));
});
