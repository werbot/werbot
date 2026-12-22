import { createRawSnippet } from 'svelte';
import { render } from 'svelte/server';
import { expect, test, vi } from 'vitest';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import LeftoverList from './LeftoverList.svelte';

const data = vi.hoisted(() => ({ features: { features: [] as string[], planState: 'active', status: 'valid' }, session: { role: 0 } }));
vi.mock('$app/state', () => ({ page: { data } }));
vi.mock('#lib/ext/settings.js', () => ({
	settingsSections: [{ href: '/settings/scim', feature: 'scim', icon: 'person_add', leftover: async () => [] }]
}));
vi.mock('#lib/ext/nav.js', () => ({ navItems: [] }));

const fallback = createRawSnippet(() => ({ render: () => '<p>not licensed</p>' }));
const first = (role: Role, planState = 'active') => {
	data.session.role = role;
	data.features.planState = planState;
	return render(LeftoverList, { props: { href: '/settings/scim', feature: 'SCIM', fallback } }).body;
};

// the first paint: the question runs for who may ask, everyone else sees the page as before
test('shows the fallback to whoever may not ask', () => {
	expect(first(Role.OWNER)).not.toContain('not licensed');
	expect(first(Role.ADMIN)).not.toContain('not licensed');
	expect(first(Role.MEMBER)).toContain('not licensed');
	expect(first(Role.OWNER, '')).toContain('not licensed');
});
