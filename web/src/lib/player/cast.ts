/**
 * An asciicast of an exec session (no PTY) holds bare "\n": a terminal moves
 * the cursor down without a carriage return, so lines drift right. Output
 * events get "\r\n"; the header, input and other events stay as recorded.
 */
export function crlf(cast: string): string {
	return cast
		.split('\n')
		.map((line, i) => {
			if (i === 0 || !line) return line;
			try {
				const ev = JSON.parse(line);
				if (!Array.isArray(ev) || ev[1] !== 'o' || typeof ev[2] !== 'string') return line;
				ev[2] = ev[2].replace(/\r?\n/g, '\r\n');
				return JSON.stringify(ev);
			} catch {
				return line;
			}
		})
		.join('\n');
}
