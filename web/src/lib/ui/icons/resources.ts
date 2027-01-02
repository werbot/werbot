/** Outline icons of the kinds of resources, drawn for werbot: the set has none for them. */
import type { IconDef } from '../icons.js';

const line = (shapes: string): IconDef => ({
	body: `<g fill="none" stroke="currentColor" stroke-width="1.25" stroke-linecap="round" stroke-linejoin="round">${shapes}</g>`
});

export const resourceIcons: Record<string, IconDef> = {
	'resources/database': line(
		'<ellipse cx="10" cy="5" rx="6.5" ry="2.5"/><path d="M3.5 5v10c0 1.4 2.9 2.5 6.5 2.5s6.5-1.1 6.5-2.5V5M3.5 10c0 1.4 2.9 2.5 6.5 2.5s6.5-1.1 6.5-2.5"/>'
	),
	'resources/container': line('<path d="M10 2.5 16.5 6v8L10 17.5 3.5 14V6zM3.5 6 10 9.5 16.5 6M10 9.5v8"/>'),
	'resources/window': line('<rect x="2.5" y="3.5" width="15" height="13" rx="2"/><path d="M2.5 7.5h15M5 5.5h.01M7 5.5h.01"/>'),
	'resources/rack': line('<rect x="3" y="3" width="14" height="6" rx="1.5"/><rect x="3" y="11" width="14" height="6" rx="1.5"/><path d="M6 6h.01M6 14h.01M9 6h5M9 14h5"/>'),
	'resources/terminal': line('<rect x="2.5" y="3.5" width="15" height="13" rx="2"/><path d="m5.5 7.5 3 2.5-3 2.5M10.5 13h4"/>')
};
