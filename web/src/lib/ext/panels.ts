// Extension point: panels of an edition with modules inside the access
// request drawer and on the session page. The core has none; the Enterprise
// overlay replaces this file. A panel shows when visiblePanels()
// (#lib/features) allows it and gets the request or session as `item`.
import type { Component } from 'svelte';
import type { AccessRequest } from '#lib/gen/werbot/v1/access_request_pb.js';
import type { Session } from '#lib/gen/werbot/v1/session_pb.js';

export type Panel<T> = { feature: string; roles?: Array<'owner' | 'admin' | 'member'>; component: Component<{ item: T }> };

export const requestPanels: Panel<AccessRequest>[] = [];

export const sessionPanels: Panel<Session>[] = [];
