import { Code, ConnectError } from '@connectrpc/connect';
import type { ConsolePost, OpenConsoleResponse } from '#lib/gen/werbot/v1/app_pb.js';
import { m } from '#lib/paraglide/messages.js';

/** The resource types that open a cloud console: no gateway, no credential, no connector kinds. */
export const isConsole = (type: string | undefined) => type === 'gcp_console' || type === 'azure_portal';

type Post = Pick<ConsolePost, 'acsUrl' | 'samlResponse' | 'relayState'>;

/** The form that posts a SAML response to a console. Built with DOM calls, never from HTML text:
 * the response signs the user in and goes nowhere but this form. */
export function buildPostForm(doc: Document, { acsUrl, samlResponse, relayState }: Post): HTMLFormElement {
	const form = doc.createElement('form');
	form.method = 'post';
	form.action = acsUrl;
	for (const [name, value] of [
		['SAMLResponse', samlResponse],
		['RelayState', relayState]
	]) {
		if (!value) continue;
		const input = doc.createElement('input');
		input.type = 'hidden';
		input.name = name;
		input.value = value;
		form.append(input);
	}
	return form;
}

/** Takes the browser to a console: the address the server named, or a post of its response to the ACS. */
export function openConsole(target: OpenConsoleResponse['target'], doc: Document = document, nav: (url: string) => void = (url) => location.replace(url)) {
	if (target.case === 'url') nav(target.value);
	if (target.case !== 'post') return;
	const form = buildPostForm(doc, target.value);
	doc.body.append(form);
	form.submit();
	// the submission has its data: the page a browser may restore on Back keeps no response
	form.remove();
}

/** What a console page asks for: the request the cloud started comes in the query, both are empty on a click in Werbot. */
export const consoleRequest = (resourceId: string, query: { get(name: string): string | null }) => ({
	resourceId,
	inResponseTo: query.get('in_response_to') ?? '',
	relayState: query.get('relay_state') ?? ''
});

/** Why a console did not open, and whether a second try can help; null for any other failure. */
export function consoleRefusal(e: unknown): { text: string; retry: boolean } | null {
	const { code, rawMessage } = ConnectError.from(e);
	if (code === Code.NotFound) return { text: m.apps_console_refused(), retry: false };
	// still refused after the step-up dialog (or the dialog was closed): a code never meets a passkey-only rule
	if (code === Code.PermissionDenied && rawMessage === 'mfa required') return { text: m.apps_console_mfa(), retry: true };
	if (code !== Code.FailedPrecondition) return null;
	return { text: m.apps_console_not_opened({ reason: rawMessage.replace(/: failed precondition$/, '') }), retry: false };
}
