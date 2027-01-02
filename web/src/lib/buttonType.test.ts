import { render } from 'svelte/server';
import { expect, test } from 'vitest';
import CopyKey from '#lib/hosts/CopyKey.svelte';
import FileItem from '#lib/ui/components/FileItem.svelte';

// both stand inside forms: a button without a type would save the form around it
test('the buttons of a copied value and of a chosen file submit nothing', () => {
	const bodies = [
		render(CopyKey, { props: { value: 'key' } }).body,
		render(CopyKey, { props: { value: 'key', line: true } }).body,
		render(FileItem, { props: { name: 'id_ed25519', ondownload: () => {}, ondelete: () => {} } }).body
	];
	const buttons = bodies.flatMap((body) => body.match(/<button[^>]*>/g) ?? []);
	expect(buttons.length).toBe(4);
	for (const button of buttons) expect(button).toContain('type="button"');
});
