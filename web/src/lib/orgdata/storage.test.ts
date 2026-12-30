import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import { expect, test } from 'vitest';
import { OrgStorageSchema } from '#lib/gen/werbot/v1/organization_pb.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';
import { canChange, movesObjects, needsSecret, recordingsNote, saveProblem, toDraft, toRequest, unreadableWarning } from './storage';

const saved = create(OrgStorageSchema, { endpoint: 'https://s3.example.test', bucket: 'recordings', prefix: 'werbot/', region: 'eu-west-1', accessKey: 'AKIA1' });

test('the draft never holds the secret', () => {
	expect(toDraft(saved)).toEqual({ endpoint: saved.endpoint, bucket: 'recordings', prefix: 'werbot/', region: 'eu-west-1', accessKey: 'AKIA1', secretAccessKey: '' });
	expect(toDraft().secretAccessKey).toBe('');
});

test('the request trims every field, a pasted secret too', () => {
	const req = toRequest({ endpoint: ' https://s3.example.test ', bucket: ' b ', prefix: ' p/ ', region: ' r ', accessKey: ' a ', secretAccessKey: ' s\n' });
	expect(req).toEqual({ endpoint: 'https://s3.example.test', bucket: 'b', prefix: 'p/', region: 'r', accessKey: 'a', secretAccessKey: 's' });
});

test('endpoint, bucket and prefix move the objects; region and keys do not', () => {
	for (const k of ['endpoint', 'bucket', 'prefix'] as const) expect(movesObjects(saved, { ...toDraft(saved), [k]: 'other' }), k).toBe(true);
	for (const k of ['region', 'accessKey', 'secretAccessKey'] as const) expect(movesObjects(saved, { ...toDraft(saved), [k]: 'other' }), k).toBe(false);
});

test('another spelling of the saved endpoint is the same address', () => {
	for (const endpoint of ['https://S3.example.test', 'https://s3.example.test/', 'https://s3.example.test:443']) {
		expect(movesObjects(saved, { ...toDraft(saved), endpoint }), endpoint).toBe(false);
		expect(needsSecret(saved, { ...toDraft(saved), endpoint }), endpoint).toBe(false);
	}
	expect(movesObjects(saved, { ...toDraft(saved), endpoint: 'https://s3.example.test:8443' })).toBe(true);
});

test('a stored secret is kept only with the same endpoint, bucket and access key', () => {
	expect(needsSecret(undefined, toDraft())).toBe(true);
	expect(needsSecret(saved, toDraft(saved))).toBe(false);
	for (const k of ['prefix', 'region'] as const) expect(needsSecret(saved, { ...toDraft(saved), [k]: 'other' }), k).toBe(false);
	for (const k of ['endpoint', 'bucket', 'accessKey'] as const) expect(needsSecret(saved, { ...toDraft(saved), [k]: 'other' }), k).toBe(true);
});

test('the warning names the number of recordings, and there is none without one', () => {
	expect(unreadableWarning(0n)).toBe('');
	expect(unreadableWarning(3n)).toContain('3');
	expect(unreadableWarning(3n)).toContain('64 MiB');
});

test('the count is of the bucket that is set, and of every own bucket without one', () => {
	expect(recordingsNote(saved, 0n)).toBe('');
	expect(recordingsNote(saved, 2n)).toContain('in this bucket: 2');
	expect(recordingsNote(undefined, 2n)).toContain('in own buckets: 2');
});

test('only an owner changes the bucket', () => {
	expect(canChange(Role.OWNER)).toBe(true);
	expect(canChange(Role.ADMIN)).toBe(false);
	expect(canChange(Role.MEMBER)).toBe(false);
});

test('a refusal of one setting stands at its field', () => {
	const bad = (text: string) => saveProblem(new ConnectError(`${text}: invalid argument`, Code.InvalidArgument));
	const names = { bucket: 'bucket', prefix: 'prefix', region: 'region', access_key: 'accessKey', secret_access_key: 'secretAccessKey' };
	for (const [name, field] of Object.entries(names)) expect(bad(`${name}: required`), name).toEqual({ field, text: 'Required' });
	// the server says one thing for every refused address; the page says what an address may be
	const endpoint = bad('endpoint: must be https://host or https://host:port');
	expect(endpoint?.field).toBe('endpoint');
	for (const part of ['https://host:port', 'xn--', 'dot at the end', 'leading zero']) expect(endpoint?.text).toContain(part);
});

test('a failed check of the bucket names the operation and the code', () => {
	for (const [step, words] of [['put', 'writing'], ['get', 'reading'], ['delete', 'deleting'], ['list', 'listing']]) {
		const problem = saveProblem(new ConnectError(`storage check failed: ${step}: AccessDenied: invalid argument`, Code.InvalidArgument));
		expect(problem?.field, step).toBeUndefined();
		expect(problem?.text, step).toContain('AccessDenied');
		expect(problem?.text, step).toContain(words);
	}
});

test('a refused listing names the permission that is missing', () => {
	for (const right of ['s3:ListBucket', 's3:ListBucketVersions', 's3:GetBucketVersioning']) {
		const problem = saveProblem(new ConnectError(`storage check failed: list: AccessDenied (needs ${right}): invalid argument`, Code.InvalidArgument));
		expect(problem, right).toEqual({ text: `The bucket did not pass the check: listing the bucket failed with AccessDenied (needs ${right}).` });
	}
});

test('any other refusal is left to the common error texts', () => {
	expect(saveProblem(new ConnectError('bucket: taken', Code.FailedPrecondition))).toBeNull();
	expect(saveProblem(new ConnectError('boom', Code.Unavailable))).toBeNull();
	expect(saveProblem(new ConnectError('something else: invalid argument', Code.InvalidArgument))).toBeNull();
});
