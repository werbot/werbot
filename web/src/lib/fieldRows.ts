/** The form rows of fields: two consecutive half fields share a row; any other field has a row of its own. */
export function rows<T extends { half?: boolean }>(fields: T[]): T[][] {
	const out: T[][] = [];
	for (const f of fields) {
		const last = out.at(-1);
		if (f.half && last?.length === 1 && last[0].half) last.push(f);
		else out.push([f]);
	}
	return out;
}
