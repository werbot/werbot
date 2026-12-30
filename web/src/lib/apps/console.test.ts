import { Code, ConnectError } from '@connectrpc/connect';
import { expect, test, vi } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { buildPostForm, consoleRefusal, consoleRequest, isConsole, openConsole } from './console.js';

/** The few DOM calls the post form makes, without a DOM. submit records how many forms the page holds then. */
function fakeDoc() {
	const submit = vi.fn(() => body.children.length);
	const element = (tag: string) => ({
		tag,
		children: [] as Record<string, unknown>[],
		append(...nodes: Record<string, unknown>[]) {
			this.children.push(...nodes);
		},
		submit,
		remove() {
			body.children.splice(body.children.indexOf(this), 1);
		}
	});
	const body = element('body');
	return { doc: { createElement: element, body } as unknown as Document, body, submit };
}

const post = { acsUrl: 'https://acs.example.test/acs', samlResponse: 'PHNhbWw+', relayState: 'https://console.example.test/' };
const fields = (form: unknown) => (form as { children: { type: string; name: string; value: string }[] }).children.map(({ type, name, value }) => [type, name, value]);

test('the types that open a cloud console', () => {
	expect(['gcp_console', 'azure_portal', 'site', 'ssh', undefined].map(isConsole)).toEqual([true, true, false, false, false]);
});

test('the post form posts the response and the relay state to the ACS', () => {
	const form = buildPostForm(fakeDoc().doc, post);
	expect([form.method, form.action]).toEqual(['post', post.acsUrl]);
	expect(fields(form)).toEqual([
		['hidden', 'SAMLResponse', post.samlResponse],
		['hidden', 'RelayState', post.relayState]
	]);
	expect(fields(buildPostForm(fakeDoc().doc, { ...post, relayState: '' }))).toEqual([['hidden', 'SAMLResponse', post.samlResponse]]);
});

test('a url target is opened without a form', () => {
	const { doc, body, submit } = fakeDoc();
	const nav = vi.fn();
	openConsole({ case: 'url', value: 'https://portal.example.test/t' }, doc, nav);
	expect(nav).toHaveBeenCalledExactlyOnceWith('https://portal.example.test/t');
	expect(body.children).toEqual([]);
	expect(submit).not.toHaveBeenCalled();
});

test('a post target submits its form once from inside the page and leaves no response behind', () => {
	const { doc, body, submit } = fakeDoc();
	const nav = vi.fn();
	openConsole({ case: 'post', value: { ...post, $typeName: 'werbot.v1.ConsolePost' } }, doc, nav);
	expect(submit).toHaveBeenCalledOnce();
	expect(submit).toHaveReturnedWith(1);
	expect(body.children).toEqual([]);
	expect(nav).not.toHaveBeenCalled();
});

test('the call passes on the request the cloud started, and nothing on a click here', () => {
	expect(consoleRequest('r', new URLSearchParams('in_response_to=_id1&relay_state=a%26b&other=x'))).toEqual({ resourceId: 'r', inResponseTo: '_id1', relayState: 'a&b' });
	expect(consoleRequest('r', new URLSearchParams())).toEqual({ resourceId: 'r', inResponseTo: '', relayState: '' });
});

test('why a console did not open, and whether a second try can help', () => {
	expect(consoleRefusal(new ConnectError('resource not found', Code.NotFound))).toEqual({ text: m.apps_console_refused(), retry: false });
	// the step-up dialog was cancelled, or a code did not satisfy a passkey-only rule: the text covers both
	expect(consoleRefusal(new ConnectError('mfa required', Code.PermissionDenied))).toEqual({ text: m.apps_console_mfa(), retry: true });
	expect(consoleRefusal(new ConnectError('user has no email: failed precondition', Code.FailedPrecondition))).toEqual({
		text: m.apps_console_not_opened({ reason: 'user has no email' }),
		retry: false
	});
	expect(consoleRefusal(new ConnectError('a console needs a browser session', Code.PermissionDenied))).toBeNull();
	expect(consoleRefusal(new ConnectError('down', Code.Unavailable))).toBeNull();
});
