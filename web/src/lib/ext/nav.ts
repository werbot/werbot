// Extension point: menu items of an edition with modules. The core has none;
// the Enterprise overlay replaces this file. An item shows when visible()
// (#lib/features) allows it, in its `section`, at the end of its `group`.
import type { ExtItem } from '#lib/shell/nav.js';

export const navItems: ExtItem[] = [];
