import type { MessageInitShape } from '@bufbuild/protobuf';
import type { CreateRequestRequest, CreateRequestRequestSchema } from '#lib/gen/werbot/v1/access_request_pb.js';
import { parseDuration } from '#lib/duration.js';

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
