import type { MessageInitShape } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import type { CreateRequestRequest, CreateRequestRequestSchema } from '#lib/gen/werbot/v1/access_request_pb.js';
import { parseDuration } from '#lib/duration.js';
import { serverText } from '#lib/errors.js';

/** The new-request form: plain strings the drawer binds to. */
export interface RequestForm {
	resourceId: string;
	/** text duration ("2h"); empty: the organization default */
	duration: string;
	reason: string;
	/** an ITSM ticket key; blank: none */
	ticket: string;
	breakGlass: boolean;
}

export const blankRequest: RequestForm = { resourceId: '', duration: '', reason: '', ticket: '', breakGlass: false };

/** the plain init object (no $typeName) of a CreateRequest call */
export type RequestInput = Exclude<MessageInitShape<typeof CreateRequestRequestSchema>, CreateRequestRequest>;

/** The CreateRequest fields of a form; null when the duration does not parse. */
export function toCreateRequest(f: RequestForm): RequestInput | null {
	const duration = f.duration.trim() ? parseDuration(f.duration) : undefined;
	if (duration === null) return null;
	return { resourceId: f.resourceId, duration, reason: f.reason, ticket: f.ticket.trim(), breakGlass: f.breakGlass };
}

// the refusals of the ITSM ticket check: "ticket system <s> is not configured", "conflicting ticket requirements", "ticket system unavailable"
const ticketRefusal = /^(conflicting )?ticket /;

/** What failToast shows for a refused request: the server text of an invalid field or of a ticket refusal; any other error passes unchanged. */
export function refusal(e: unknown): unknown {
	const c = ConnectError.from(e);
	const ticket = (c.code === Code.FailedPrecondition || c.code === Code.Unavailable) && ticketRefusal.test(c.rawMessage);
	return ticket ? c.rawMessage : serverText(e);
}
