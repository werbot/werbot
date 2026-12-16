// Extension point: menu items of an edition with modules. The core has none;
// the Enterprise overlay replaces this file. An item shows when visible()
// (#lib/features) allows it, in its `section` (default: access).
import type { NavItem } from '#lib/shell/nav.js';

export const navItems: NavItem[] = [];
