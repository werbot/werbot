import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { dbURL } from './db';

// serverEnv is the environment of a werbot server of the stand on the given ports of the loopback.
export function serverEnv(ports: { http: number; gateway: number; ssh: number; internal: number }): Record<string, string> {
	return {
		WERBOT_ENV: 'development',
		WERBOT_GATEWAY_ADDR: `127.0.0.1:${ports.gateway}`,
		WERBOT_GATEWAY_SSH_ADDR: `127.0.0.1:${ports.ssh}`,
		WERBOT_HTTP_ADDR: `127.0.0.1:${ports.http}`,
		WERBOT_INTERNAL_ADDR: `127.0.0.1:${ports.internal}`,
		WERBOT_INTERNAL_URL: `https://127.0.0.1:${ports.internal}`,
		WERBOT_LOCAL_POOL_ALLOW_LOOPBACK: 'true', // the telnet target listens on loopback
		WERBOT_PUBLIC_URL: `http://localhost:${ports.http}`, // a domain name: passkeys need one
		WERBOT_DATABASE_URL: dbURL,
		// the e2e database is recreated per run, so the embedded gateway needs a fresh identity
		WERBOT_DATA_DIR: mkdtempSync(join(tmpdir(), 'werbot-e2e-')),
		WERBOT_SECRET_KEY: 'AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=',
		HTTPS_PROXY: 'http://127.0.0.1:9', // feed jobs fail fast; loopback is never proxied
		WERBOT_LOG_FORMAT: 'json' // SMTP unset: LogMailer prints emails to the log
	};
}
