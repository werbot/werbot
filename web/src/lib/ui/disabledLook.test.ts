import { readFileSync } from 'node:fs';
import { compile } from 'svelte/compiler';
import { expect, test } from 'vitest';

const read = (file: string) => readFileSync(new URL(file, import.meta.url), 'utf8');

// A control dims by its own :disabled state, not by a prop: a parent
// <fieldset disabled> (an admin's read-only drawer, an expired license)
// turns the control off without the prop and must dim it too. Inside a
// .miso-dim-fieldset, which dims the whole fieldset, it must not dim again.
const rule = (file: string, block: string) => {
	const css = compile(read(file), { filename: file, css: 'external' }).css?.code ?? '';
	return css.match(new RegExp(`\\.${block}[^{}]*:has\\([^{}]*:disabled[^{}]*\\)[^{}]*\\{\\s*opacity:`))?.[0] ?? '';
};

test.each([
	['./components/FilledField.svelte', 'miso-filled'],
	['./components/Checkbox.svelte', 'miso-checkbox'],
	['./components/TagBox.svelte', 'miso-tags'],
	['../FilledSelect.svelte', 'fsel']
])('%s dims a disabled control once', (file, block) => {
	const dim = rule(file, block);
	expect(dim, 'a rule on :disabled').not.toBe('');
	expect(dim, 'skipped inside a dimmed fieldset').toContain(':not(.miso-dim-fieldset:disabled ');
});

test('a .miso-dim-fieldset dims its disabled fieldset', () => {
	expect(read('./styles/base.css')).toMatch(/\.miso-dim-fieldset:disabled\s*\{\s*opacity:/);
});
