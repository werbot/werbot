import { describe, expect, it } from 'vitest';
import { activeTab, tabLinks } from './tabs.js';

const opts = [
	{ value: 'mine', label: 'Mine' },
	{ value: 'all', label: 'All' },
	{ value: 'tools', label: 'Tools', href: '/x/tools' }
];

describe('tabs', () => {
	it('links the first tab to base and the others to ?tab=', () => {
		expect(tabLinks('/activity/requests', opts).map((o) => o.href)).toEqual(['/activity/requests', '/activity/requests?tab=all', '/x/tools']);
	});

	it('reads the active tab from ?tab= and falls back to the first', () => {
		expect(activeTab(new URL('http://h/activity/requests?tab=all'), opts)).toBe('all');
		expect(activeTab(new URL('http://h/activity/requests?tab=nope'), opts)).toBe('mine');
		expect(activeTab(new URL('http://h/activity/requests'), opts)).toBe('mine');
	});
});
