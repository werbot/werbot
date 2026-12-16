import type { AccessRequest } from '#lib/gen/werbot/v1/access_request_pb.js';
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';
import type { Panel } from '#lib/ext/panels.js';
import { Role } from '#lib/gen/werbot/v1/user_pb.js';

/** An item shows when it needs no feature or the license has any one of its features, and it names no roles or the user's role. */
export function visible(item: { feature?: string | string[]; roles?: string[] }, f: Pick<GetFeaturesResponse, 'features'>, role: string): boolean {
	const needs = [item.feature ?? []].flat();
	return (!needs.length || needs.some((n) => f.features.includes(n))) && (!item.roles?.length || item.roles.includes(role));
}

/** The role name visible() compares: owner, admin or member ('' when unknown). */
export function roleName(r: Role): string {
	return Role[r]?.toLowerCase() ?? '';
}

/** The extension panels the license and the user's role allow. */
export function visiblePanels<T>(ps: Panel<T>[], f: Pick<GetFeaturesResponse, 'features'>, role: string): Panel<T>[] {
	return ps.filter((p) => visible(p, f, role));
}

/** Only who may decide a command or plan approval asks for an explanation, and only with an LLM configured. */
export function canExplain(r: Pick<AccessRequest, 'kind' | 'canDecide'>, f: Pick<GetFeaturesResponse, 'llmConfigured'>): boolean {
	return f.llmConfigured && r.canDecide && (r.kind === 'command' || r.kind === 'plan');
}
