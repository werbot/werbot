import type { Page } from '@playwright/test';

// the primary menu and the column of the picked section
export const rail = (page: Page) => page.locator('aside.pm');
export const column = (page: Page) => page.locator('aside.cc');
