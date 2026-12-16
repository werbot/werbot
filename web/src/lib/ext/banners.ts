// Extension point: banners above the app content, such as the license state
// of an edition with modules. The core has none; the Enterprise overlay
// replaces this file. A function returns null when its banner does not apply.
import type { BannerTone } from '#lib/ui/index.js';
import type { GetFeaturesResponse } from '#lib/gen/werbot/v1/system_pb.js';

export type ExtBanner = { tone: BannerTone; text: string };

export const banners: Array<(f: GetFeaturesResponse, role: string, now: Date) => ExtBanner | null> = [];
