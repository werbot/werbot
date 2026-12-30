import type { Environment } from 'vitest/runtime';

// $effect runs only in code compiled for the browser; the timers under test need no DOM
export default { name: 'effects', viteEnvironment: 'client', setup: () => ({ teardown() {} }) } satisfies Environment;
