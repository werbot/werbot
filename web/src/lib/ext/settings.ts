// Extension point: settings pages of an edition with modules. The core has
// none; the Enterprise overlay replaces this file. A page shows in the
// Security group of the organization section when visible() (#lib/features) allows it.
import type { NavItem } from '#lib/shell/nav.js';

export const settingsSections: NavItem[] = [];
