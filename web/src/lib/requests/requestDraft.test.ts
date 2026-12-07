import { expect, test } from 'vitest';
import { Code, ConnectError } from '@connectrpc/connect';
import { blankRequest, refusal, toCreateRequest } from './requestDraft';

test('toCreateRequest sends ticket', () => {
	const form = { ...blankRequest, resourceId: 'r1', ticket: ' OPS-12 ' };
	expect(toCreateRequest(form)!.ticket).toBe('OPS-12');
	expect(toCreateRequest({ ...form, ticket: '' })!.ticket).toBe('');
	expect(toCreateRequest({ ...form, ticket: '   ' })!.ticket).toBe('');
});

test('toCreateRequest keeps the other fields; a bad duration is refused', () => {
	const form = { ...blankRequest, resourceId: 'r1', reason: ' deploy ', breakGlass: true };
	expect(toCreateRequest(form)).toEqual({ resourceId: 'r1', duration: undefined, reason: ' deploy ', ticket: '', breakGlass: true });
	expect(toCreateRequest({ ...form, duration: '2h' })!.duration?.seconds).toBe(7200n);
	expect(toCreateRequest({ ...form, duration: '2x' })).toBeNull();
});

test('refusal keeps the server text of invalid fields and ticket refusals only', () => {
	const err = (code: Code, text: string) => new ConnectError(text, code);
	expect(refusal(err(Code.InvalidArgument, 'ticket is required'))).toBe('ticket is required');
	expect(refusal(err(Code.FailedPrecondition, 'ticket system jira is not configured'))).toBe('ticket system jira is not configured');
	expect(refusal(err(Code.FailedPrecondition, 'conflicting ticket requirements'))).toBe('conflicting ticket requirements');
	expect(refusal(err(Code.Unavailable, 'ticket system unavailable'))).toBe('ticket system unavailable');
	// other refusals of these codes keep the generic text: the error object passes through
	const other = err(Code.Unavailable, 'upstream connect error');
	expect(refusal(other)).toBe(other);
	const rule = err(Code.FailedPrecondition, 'approval rule unavailable');
	expect(refusal(rule)).toBe(rule);
	// "ticket" counts only at the start of the text
	for (const code of [Code.FailedPrecondition, Code.Unavailable]) {
		const inner = err(code, 'upstream ticket service down');
		expect(refusal(inner)).toBe(inner);
	}
	const denied = err(Code.PermissionDenied, 'ticket system unavailable');
	expect(refusal(denied)).toBe(denied);
});
