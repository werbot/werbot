import { defineConfig, devices } from '@playwright/test';
import { serverEnv } from './e2e/support/server';

export default defineConfig({
	testDir: 'e2e',
	workers: 1,
	retries: 0,
	use: { baseURL: 'http://localhost:18080', trace: 'retain-on-failure' },
	projects: [
		{ name: 'identity', testMatch: 'identity.spec.ts', use: { ...devices['Desktop Chrome'] } },
		// ee/** holds the enterprise overlay specs; werbot-ee runs them with its own config.
		{ name: 'chromium', testIgnore: ['identity.spec.ts', 'instance.spec.ts', 'login-password.spec.ts', 'multi-org.spec.ts', 'organization-data.spec.ts', 'support-access*.spec.ts', 'ee/**'], dependencies: ['identity'], use: { ...devices['Desktop Chrome'] } },
		// last: these specs leave a second organization (a deleted one stays until its purge), and specs before them expect a single-organization installation
		{ name: 'multi-org', testMatch: ['instance.spec.ts', 'login-password.spec.ts', 'multi-org.spec.ts', 'organization-data.spec.ts', 'support-access*.spec.ts'], dependencies: ['chromium'], use: { ...devices['Desktop Chrome'] } }
	],
	webServer: [
		{
			command: '../bin/werbot-server server --with-gateway > e2e/.server.log 2>&1',
			url: 'http://127.0.0.1:18080/healthz',
			reuseExistingServer: false,
			timeout: 60_000,
			env: serverEnv({ http: 18080, gateway: 18443, ssh: 2222, internal: 18444 })
		},
		{
			command: 'go run ./internal/e2e/sshtarget -addr 127.0.0.1:2022 -password e2e-secret',
			cwd: '..',
			port: 2022,
			reuseExistingServer: false,
			timeout: 120_000
		},
		{
			command: 'go run ./internal/e2e/telnettarget -addr 127.0.0.1:2023 -login e2e -password e2e-telnet',
			cwd: '..',
			port: 2023,
			reuseExistingServer: false,
			timeout: 120_000
		}
	]
});
