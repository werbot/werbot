import { render } from 'svelte/server';
import { expect, test } from 'vitest';
import { toSelectorDraft, toSubjectsDraft } from '#lib/resources/selectorDraft.js';
import SubjectsTarget from './SubjectsTarget.svelte';

const html = (agents?: boolean, allUsers = false, allAgents = false) =>
	render(SubjectsTarget, {
		props: { draft: { ...toSelectorDraft(), subjects: { ...toSubjectsDraft(), allUsers, allAgents } }, users: [], teams: [], resources: [], agents }
	}).body;

// whether the checkbox labelled label is checked in the rendered html
const checked = (body: string, label: string) => {
	const box = body.split('<label').find((l) => l.includes(`${label}<`));
	expect(box, label).toBeDefined();
	return /<input[^>]*\schecked/.test(box!);
};

test('SubjectsTarget offers All agents beside All users only when asked', () => {
	expect(html()).toContain('All users');
	expect(html()).not.toContain('All agents');
	expect(html(true)).toContain('All agents');
});

// each checkbox shows its own field of the draft: a box bound to the other field fails one of the two cases
test('All agents and All users are bound to their own fields', () => {
	const agentsOnly = html(true, false, true);
	expect(checked(agentsOnly, 'All agents')).toBe(true);
	expect(checked(agentsOnly, 'All users')).toBe(false);
	const usersOnly = html(true, true, false);
	expect(checked(usersOnly, 'All users')).toBe(true);
	expect(checked(usersOnly, 'All agents')).toBe(false);
});
