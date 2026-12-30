/** Largest binary message: the server closes the connection on one over 64 KiB. */
const MESSAGE_BYTES = 32 << 10;
/** Input on the way that the program has not taken. The server lets 64 KiB more through (inputLimit in internal/relay/input.go). */
const INPUT_WINDOW = 256 << 10;
/** The page says that the input waits once nothing was taken for so long. */
const WAITING_MS = 2000;

const CTRL_C = Uint8Array.of(3);
const PASTE_START = '\x1b[200~';
const PASTE_END = '\x1b[201~';
/** The start of a control sequence at the end of a text: ESC, ESC [ with parameters, ESC O. */
const OPEN_SEQUENCE = /\x1b(?:\[[0-?]*[ -/]*|O|[ -/]+)?$/;

/** Pasted text without control codes other than tab and line ends: none of them may end a bracketed paste or send a signal. */
export const pastedText = (text: string): string => text.replace(/[\x00-\x08\x0b\x0c\x0e-\x1f\x7f-\x9f]/g, '');

const ascii = (d: Uint8Array): string => new TextDecoder('latin1').decode(d);

/** The end of the message of d that begins at start: at most MESSAGE_BYTES, not inside a UTF-8 character or a control sequence. */
function messageEnd(d: Uint8Array, start: number): number {
	const max = start + MESSAGE_BYTES;
	if (max >= d.length) return d.length;
	let end = max;
	while (end > max - 3 && (d[end] & 0xc0) === 0x80) end--;
	return end - (OPEN_SEQUENCE.exec(ascii(d.subarray(end - 64, end)))?.[0].length ?? 0);
}

/**
 * The input of a terminal on its way to the server. Once the server reports what the program took, at most INPUT_WINDOW is on the
 * way and the rest waits here, in order; before that, and with a gateway that sends no reports, everything goes out at once.
 */
export class TerminalInput {
	#queue: Uint8Array<ArrayBuffer>[] = [];
	#reports = false;
	#out = 0; // bytes sent and not reported as taken
	#pasting = false; // the start of a bracketed paste went out and its end did not
	#timer: ReturnType<typeof setTimeout> | undefined;

	/** transmit sends one message; onwaiting tells whether the program leaves input waiting. */
	constructor(
		private transmit: (d: Uint8Array<ArrayBuffer>) => void,
		private onwaiting: (waiting: boolean) => void
	) {}

	send(d: Uint8Array<ArrayBuffer>) {
		for (let i = 0, end; i < d.length; i = end) {
			end = messageEnd(d, i);
			this.#queue.push(d.subarray(i, end));
		}
		this.#flush();
	}

	/** The program took n more bytes; the first report, of 0, says that the server sends them. */
	taken(n: number) {
		this.#reports = true;
		this.#out = Math.max(0, this.#out - n);
		this.#stopTimer();
		this.#flush();
	}

	/** A Ctrl+C from the keyboard: it goes out at once, and input that waits for the program is dropped. Returns whether there was any. */
	interrupt(): boolean {
		const cut = this.#queue.length > 0;
		this.#queue = [];
		if (cut && this.#pasting) this.#post(new TextEncoder().encode(PASTE_END));
		this.#post(CTRL_C);
		this.#watch();
		return cut;
	}

	/** The connection is over. */
	stop() {
		this.#queue = [];
		this.#stopTimer();
		this.onwaiting(false);
	}

	#flush() {
		while (this.#queue.length && (!this.#reports || this.#out + this.#queue[0].length <= INPUT_WINDOW)) this.#post(this.#queue.shift()!);
		this.#watch();
	}

	#post(d: Uint8Array<ArrayBuffer>) {
		const text = ascii(d);
		const start = text.lastIndexOf(PASTE_START);
		const end = text.lastIndexOf(PASTE_END);
		if (start !== end) this.#pasting = start > end;
		this.#out += d.length;
		this.transmit(d);
	}

	#watch() {
		if (!this.#reports) return;
		if (this.#out) this.#timer ??= setTimeout(() => this.onwaiting(true), WAITING_MS);
		else {
			this.#stopTimer();
			this.onwaiting(false);
		}
	}

	#stopTimer() {
		clearTimeout(this.#timer);
		this.#timer = undefined;
	}
}
