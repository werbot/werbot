import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';

export default defineConfig({
  site: 'https://docs.werbot.com',
  integrations: [
    starlight({
      title: 'Werbot',
      favicon: '/favicon.svg',
      customCss: ['./src/styles/custom.css'],
      social: [{ icon: 'github', label: 'GitHub', href: 'https://github.com/werbot/werbot' }],
      sidebar: [
        { label: 'Start', items: [{ slug: 'install' }, { slug: 'configuration' }, { slug: 'upgrading' }, { slug: 'api-stability' }, { slug: 'sdk' }] },
        {
          label: 'Access',
          items: [{ slug: 'jit' }, { slug: 'policies' }, { slug: 'ssh-hardening' }, { slug: 'ssh-ca' }, { slug: 'mfa' }, { slug: 'llm' }, { slug: 'sso' }, { slug: 'organizations' }, { slug: 'msp' }, { slug: 'support-access' }, { slug: 'usage' }, { slug: 'idp' }, { slug: 'idp-consoles' }, { slug: 'cli' }],
        },
        { label: 'Agents', items: [{ slug: 'agents' }, { slug: 'mcp-remote' }, { slug: 'mcp-proxy' }] },
        {
          label: 'Sessions',
          items: [{ slug: 'web-terminal' }, { slug: 'connect' }, { slug: 'apps' }, { slug: 'apps-presets' }, { slug: 'sftp' }, { slug: 'databases' }, { slug: 'redis' }, { slug: 'mongodb' }, { slug: 'elasticsearch' }, { slug: 'vnet' }, { slug: 'kubernetes' }, { slug: 'kubernetes-sessions' }, { slug: 'connectors' }],
        },
        {
          label: 'Operations',
          items: [{ slug: 'gateway' }, { slug: 'gateway-install' }, { slug: 'web' }, { slug: 'scaling' }, { slug: 'database-roles' }, { slug: 'organization-data' }, { slug: 'audit-export' }, { slug: 'vault' }, { slug: 'failure-modes' }, { slug: 'security' }],
        },
        { label: 'Enterprise', items: [{ slug: 'enterprise' }, { autogenerate: { directory: 'enterprise' } }] },
        { label: 'Cloud', items: [{ autogenerate: { directory: 'cloud' } }] },
        { label: 'Migration', items: [{ slug: 'migrate-from-boundary' }] },
        { label: 'Contributing', items: [{ slug: 'development' }] },
      ],
    }),
  ],
});
