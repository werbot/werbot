import { create, toBinary, type DescMessage, type MessageInitShape } from '@bufbuild/protobuf';
import type { Route } from '@playwright/test';

// answer fulfills a routed Connect call of the web client, which speaks binary.
export const answer = <D extends DescMessage>(route: Route, schema: D, init: MessageInitShape<D>) =>
	route.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(schema, create(schema, init))) });
