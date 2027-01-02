import { render } from 'svelte/server';
import { expect, test, vi } from 'vitest';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import PageHeader from './PageHeader.svelte';

const data = vi.hoisted(() => ({ session: { role: 0 } }));
vi.mock('$app/state', () => ({ page: { data, url: new URL('http://localhost/') } }));

const crumbs = (role: Role) => {
	data.session.role = role;
	const breadcrumbs = [{ label: 'Resources', href: '/resources' }, { label: 'db' }];
	return render(PageHeader, { props: { title: 'db', breadcrumbs } }).body;
};

test('a crumb links to its page only for a role that the page is for', () => {
	expect(crumbs(Role.OWNER)).toContain('href="/resources"');
	const member = crumbs(Role.MEMBER);
	expect(member).toContain('Resources');
	expect(member).not.toContain('href="/resources"');
	// a crumb without a link is not the page one is on
	expect(member.match(/aria-current="page"/g)).toHaveLength(1);
});
