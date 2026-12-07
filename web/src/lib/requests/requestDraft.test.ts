import { expect, test } from 'vitest';
import { blankRequest, toCreateRequest } from './requestDraft';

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
