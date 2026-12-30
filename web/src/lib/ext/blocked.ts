// Extension point: what the page of a blocked organization offers beside its
// reason, such as the portal of the payments to an owner, whose subscription
// goes on. The core has none; the Enterprise overlay replaces this file. run
// leaves the page or throws the answer of the server. role is that of
// #lib/features roleName.
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';

export type BlockedAction = { label: () => string; run: () => Promise<unknown> };

export const blockedActions: Array<(f: GetFeaturesResponse, role: string) => BlockedAction | null> = [];
