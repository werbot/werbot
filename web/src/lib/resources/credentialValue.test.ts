import { expect, test } from 'vitest';
import { credentialBytes } from './credentialValue';

const text = (b: Uint8Array) => new TextDecoder().decode(b);

test('a basic credential is the JSON object of username and password', () => {
	expect(JSON.parse(text(credentialBytes('basic', 's3:cret"', 'app')))).toEqual({ username: 'app', password: 's3:cret"' });
});

test('a cookie and a password are sent as typed', () => {
	expect(text(credentialBytes('cookie', 'sid=1; theme=dark'))).toBe('sid=1; theme=dark');
	expect(text(credentialBytes('password', 'pw', 'ignored'))).toBe('pw');
});

test('ssh_ca carries no value', () => {
	expect(credentialBytes('ssh_ca', 'x').length).toBe(0);
});
