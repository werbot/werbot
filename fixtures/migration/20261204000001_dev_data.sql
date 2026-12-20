-- Local test data: one organization with users, teams, resources, policies,
-- requests, agents and finished sessions. Applied only by scripts/migrate
-- (table goose_db_version_test), never by the server.
--
-- Every user signs in with the password "werbot-password":
--   owner@example.com (owner, instance admin), admin@example.com (admin),
--   alice, bob, carol, dave, eve @example.com (members).
--
-- Resources have no credentials, and there are no gateway pools beyond the
-- server's own and no SSO providers: all of these hold values sealed with
-- WERBOT_SECRET_KEY, so add them in the UI.
-- Fixture ids start with fe000000-: Down removes exactly them.

-- +goose Up
INSERT INTO organization (id, name, created_at) VALUES
('fe000000-0000-7000-8000-000000000001', 'Werbot Dev', now() - interval '30 days');

INSERT INTO org_setting (org_id) VALUES ('fe000000-0000-7000-8000-000000000001');

INSERT INTO users (id, email, login, name, password_hash, created_at) VALUES
('fe000000-0000-7000-8000-000000000101', 'owner@example.com', 'owner', 'Olivia Owner', '$argon2id$v=19$m=65536,t=3,p=2$d2VyYm90LWZpeHR1cmVzIQ$+Q53FPSi33t1J9qcG2uvKmbHJRncudDu8fzsceElO+k', now() - interval '30 days'),
('fe000000-0000-7000-8000-000000000102', 'admin@example.com', 'admin', 'Adam Admin', '$argon2id$v=19$m=65536,t=3,p=2$d2VyYm90LWZpeHR1cmVzIQ$+Q53FPSi33t1J9qcG2uvKmbHJRncudDu8fzsceElO+k', now() - interval '29 days'),
('fe000000-0000-7000-8000-000000000103', 'alice@example.com', 'alice', 'Alice Cooper', '$argon2id$v=19$m=65536,t=3,p=2$d2VyYm90LWZpeHR1cmVzIQ$+Q53FPSi33t1J9qcG2uvKmbHJRncudDu8fzsceElO+k', now() - interval '28 days'),
('fe000000-0000-7000-8000-000000000104', 'bob@example.com', 'bob', 'Bob Marley', '$argon2id$v=19$m=65536,t=3,p=2$d2VyYm90LWZpeHR1cmVzIQ$+Q53FPSi33t1J9qcG2uvKmbHJRncudDu8fzsceElO+k', now() - interval '27 days'),
('fe000000-0000-7000-8000-000000000105', 'carol@example.com', 'carol', 'Carol King', '$argon2id$v=19$m=65536,t=3,p=2$d2VyYm90LWZpeHR1cmVzIQ$+Q53FPSi33t1J9qcG2uvKmbHJRncudDu8fzsceElO+k', now() - interval '26 days'),
('fe000000-0000-7000-8000-000000000106', 'dave@example.com', 'dave', 'Dave Grohl', '$argon2id$v=19$m=65536,t=3,p=2$d2VyYm90LWZpeHR1cmVzIQ$+Q53FPSi33t1J9qcG2uvKmbHJRncudDu8fzsceElO+k', now() - interval '25 days'),
('fe000000-0000-7000-8000-000000000107', 'eve@example.com', 'eve', 'Eve Online', '$argon2id$v=19$m=65536,t=3,p=2$d2VyYm90LWZpeHR1cmVzIQ$+Q53FPSi33t1J9qcG2uvKmbHJRncudDu8fzsceElO+k', now() - interval '24 days');

-- Migration 00780 ran before these rows existed.
UPDATE users SET instance_admin = true WHERE id = 'fe000000-0000-7000-8000-000000000101';

INSERT INTO membership (org_id, user_id, role) VALUES
('fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000101', 'owner'),
('fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000102', 'admin'),
('fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000103', 'member'),
('fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000104', 'member'),
('fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000105', 'member'),
('fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000106', 'member'),
('fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000107', 'member');

INSERT INTO user_ssh_key (id, user_id, name, public_key, fingerprint_sha256, bound_org_id) VALUES
('fe000000-0000-7000-8000-000000000f01', 'fe000000-0000-7000-8000-000000000101', 'owner laptop', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE2okwzaeRw93g8hM15PLVzUBh40i8+5IoG1lF87xTej', 'SHA256:n9EtbjTYcqYqPqelylmA3RWMHEzeutNbFIiquKUbvyc', NULL),
('fe000000-0000-7000-8000-000000000f02', 'fe000000-0000-7000-8000-000000000103', 'alice workstation', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPjNIGcXfdxtNv80YWfx/93aeVYq1w5CATuSxvGt4XBZ', 'SHA256:7PEIN1Zsu6T9QMsNE/0de995bQTmoypfkbCLu7LsKdY', NULL);

INSERT INTO team (id, org_id, name) VALUES
('fe000000-0000-7000-8000-000000000201', 'fe000000-0000-7000-8000-000000000001', 'devops'),
('fe000000-0000-7000-8000-000000000202', 'fe000000-0000-7000-8000-000000000001', 'dba'),
('fe000000-0000-7000-8000-000000000203', 'fe000000-0000-7000-8000-000000000001', 'support');

INSERT INTO team_member (team_id, org_id, user_id) VALUES
('fe000000-0000-7000-8000-000000000201', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000103'),
('fe000000-0000-7000-8000-000000000201', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000104'),
('fe000000-0000-7000-8000-000000000202', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000105'),
('fe000000-0000-7000-8000-000000000203', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000106'),
('fe000000-0000-7000-8000-000000000203', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000107');

INSERT INTO resource (id, org_id, name, type, category, config, idle_timeout, max_duration) VALUES
('fe000000-0000-7000-8000-000000000301', 'fe000000-0000-7000-8000-000000000001', 'web-01', 'ssh', 'servers', '{"host":"10.0.1.11","port":22,"login":"ubuntu"}', NULL, NULL),
('fe000000-0000-7000-8000-000000000302', 'fe000000-0000-7000-8000-000000000001', 'web-02', 'ssh', 'servers', '{"host":"10.0.1.12","port":22,"login":"ubuntu"}', NULL, NULL),
('fe000000-0000-7000-8000-000000000303', 'fe000000-0000-7000-8000-000000000001', 'app-staging', 'ssh', 'servers', '{"host":"10.0.3.10","port":22,"login":"deploy","portForwarding":true}', '30 minutes', '8 hours'),
('fe000000-0000-7000-8000-000000000304', 'fe000000-0000-7000-8000-000000000001', 'bastion', 'ssh', 'servers', '{"host":"bastion.internal","port":2222,"login":"ops"}', NULL, NULL),
('fe000000-0000-7000-8000-000000000305', 'fe000000-0000-7000-8000-000000000001', 'legacy-switch', 'telnet', 'servers', '{"host":"10.0.5.2","port":23,"login":"admin"}', NULL, NULL),
('fe000000-0000-7000-8000-000000000306', 'fe000000-0000-7000-8000-000000000001', 'orders-db', 'postgres', 'databases', '{"host":"10.0.2.21","port":5432,"database":"orders","username":"app"}', NULL, NULL),
('fe000000-0000-7000-8000-000000000307', 'fe000000-0000-7000-8000-000000000001', 'analytics-db', 'mysql', 'databases', '{"host":"10.0.2.31","port":3306,"database":"analytics","username":"report"}', NULL, NULL),
('fe000000-0000-7000-8000-000000000308', 'fe000000-0000-7000-8000-000000000001', 'cache', 'redis', 'databases', '{"host":"10.0.2.41","port":6379}', NULL, NULL);

INSERT INTO resource_label (resource_id, org_id, key, value) VALUES
('fe000000-0000-7000-8000-000000000301', 'fe000000-0000-7000-8000-000000000001', 'env', 'prod'),
('fe000000-0000-7000-8000-000000000301', 'fe000000-0000-7000-8000-000000000001', 'role', 'web'),
('fe000000-0000-7000-8000-000000000302', 'fe000000-0000-7000-8000-000000000001', 'env', 'prod'),
('fe000000-0000-7000-8000-000000000302', 'fe000000-0000-7000-8000-000000000001', 'role', 'web'),
('fe000000-0000-7000-8000-000000000303', 'fe000000-0000-7000-8000-000000000001', 'env', 'staging'),
('fe000000-0000-7000-8000-000000000304', 'fe000000-0000-7000-8000-000000000001', 'env', 'prod'),
('fe000000-0000-7000-8000-000000000305', 'fe000000-0000-7000-8000-000000000001', 'env', 'legacy'),
('fe000000-0000-7000-8000-000000000306', 'fe000000-0000-7000-8000-000000000001', 'env', 'prod'),
('fe000000-0000-7000-8000-000000000306', 'fe000000-0000-7000-8000-000000000001', 'role', 'db'),
('fe000000-0000-7000-8000-000000000307', 'fe000000-0000-7000-8000-000000000001', 'env', 'prod'),
('fe000000-0000-7000-8000-000000000307', 'fe000000-0000-7000-8000-000000000001', 'role', 'db'),
('fe000000-0000-7000-8000-000000000308', 'fe000000-0000-7000-8000-000000000001', 'env', 'staging');

INSERT INTO access_binding (id, org_id, subject_type, subject_id, resource_id, label_selector, created_by) VALUES
('fe000000-0000-7000-8000-000000000501', 'fe000000-0000-7000-8000-000000000001', 'team', 'fe000000-0000-7000-8000-000000000201', NULL, '{"role":"web"}', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000502', 'fe000000-0000-7000-8000-000000000001', 'team', 'fe000000-0000-7000-8000-000000000201', 'fe000000-0000-7000-8000-000000000303', NULL, 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000503', 'fe000000-0000-7000-8000-000000000001', 'team', 'fe000000-0000-7000-8000-000000000202', NULL, '{"role":"db"}', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000504', 'fe000000-0000-7000-8000-000000000001', 'user', 'fe000000-0000-7000-8000-000000000106', 'fe000000-0000-7000-8000-000000000303', NULL, 'fe000000-0000-7000-8000-000000000102'),
('fe000000-0000-7000-8000-000000000505', 'fe000000-0000-7000-8000-000000000001', 'user', 'fe000000-0000-7000-8000-000000000107', 'fe000000-0000-7000-8000-000000000305', NULL, 'fe000000-0000-7000-8000-000000000102');

INSERT INTO approval_policy (id, org_id, name, resource_selector, requesters, approvers, mode, max_duration, require_reason, four_eyes, break_glass, created_by) VALUES
('fe000000-0000-7000-8000-000000000801', 'fe000000-0000-7000-8000-000000000001', 'prod-servers', '{"labels":{"env":"prod","role":"web"}}', '{"all_users":true}', '{}', 'manual', '4 hours', true, false, true, 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000802', 'fe000000-0000-7000-8000-000000000001', 'staging-auto', '{"labels":{"env":"staging"}}', '{"teams":["fe000000-0000-7000-8000-000000000203"]}', '{}', 'auto', '1 hour', false, false, false, 'fe000000-0000-7000-8000-000000000101');

INSERT INTO approval (id, org_id, kind, requester_user_id, resource_id, duration, reason, policy_id, status, decided_by, decided_at, comment, expires_at, created_at) VALUES
('fe000000-0000-7000-8000-000000000901', 'fe000000-0000-7000-8000-000000000001', 'access', 'fe000000-0000-7000-8000-000000000107', 'fe000000-0000-7000-8000-000000000301', '2 hours', 'INC-1042: check nginx logs', 'fe000000-0000-7000-8000-000000000801', 'pending', NULL, NULL, '', now() + interval '50 minutes', now() - interval '10 minutes'),
('fe000000-0000-7000-8000-000000000902', 'fe000000-0000-7000-8000-000000000001', 'access', 'fe000000-0000-7000-8000-000000000104', 'fe000000-0000-7000-8000-000000000302', '4 hours', 'Release 2.14 rollout', 'fe000000-0000-7000-8000-000000000801', 'approved', 'fe000000-0000-7000-8000-000000000102', now() - interval '1 hour', 'ok', now() - interval '30 minutes', now() - interval '90 minutes'),
('fe000000-0000-7000-8000-000000000903', 'fe000000-0000-7000-8000-000000000001', 'access', 'fe000000-0000-7000-8000-000000000106', 'fe000000-0000-7000-8000-000000000301', '1 hour', 'Just curious', 'fe000000-0000-7000-8000-000000000801', 'denied', 'fe000000-0000-7000-8000-000000000102', now() - interval '2 days', 'Not needed for support', now() - interval '2 days', now() - interval '2 days 1 hour');

INSERT INTO access_grant (id, org_id, approval_id, user_id, resource_id, expires_at, created_by, created_at) VALUES
('fe000000-0000-7000-8000-000000000a01', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000902', 'fe000000-0000-7000-8000-000000000104', 'fe000000-0000-7000-8000-000000000302', now() + interval '3 hours', 'fe000000-0000-7000-8000-000000000102', now() - interval '1 hour');

INSERT INTO lock (id, org_id, target_type, target_id, reason, expires_at, created_by) VALUES
('fe000000-0000-7000-8000-000000000b01', 'fe000000-0000-7000-8000-000000000001', 'resource', 'fe000000-0000-7000-8000-000000000305', 'Decommissioning: firmware upgrade', now() + interval '7 days', 'fe000000-0000-7000-8000-000000000101');

INSERT INTO command_class_rule (id, org_id, pattern, classes, created_by) VALUES
('fe000000-0000-7000-8000-000000000c01', 'fe000000-0000-7000-8000-000000000001', './deploy.sh', '{write}', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000c02', 'fe000000-0000-7000-8000-000000000001', 'backup-*', '{read}', 'fe000000-0000-7000-8000-000000000101');

INSERT INTO command_rule (id, org_id, name, subjects, resource_selector, classes, effect, message, created_by) VALUES
('fe000000-0000-7000-8000-000000000c11', 'fe000000-0000-7000-8000-000000000001', 'no-destructive-prod', '{"all_users":true,"all_agents":true}', '{"labels":{"env":"prod"}}', '{destructive}', 'deny', 'Destructive commands are blocked in prod', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000c12', 'fe000000-0000-7000-8000-000000000001', 'sudo-needs-approval', '{"teams":["fe000000-0000-7000-8000-000000000203"]}', '{"labels":{"env":"staging"}}', '{privilege}', 'approval', 'Ask an admin for sudo', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000c13', 'fe000000-0000-7000-8000-000000000001', 'agents-read-only', '{"all_agents":true}', '{"labels":{"role":"db"}}', '{write,destructive,privilege}', 'deny', '', 'fe000000-0000-7000-8000-000000000101');

INSERT INTO path_rule (id, org_id, name, subjects, resource_selector, paths, access, effect, message, created_by) VALUES
('fe000000-0000-7000-8000-000000000c21', 'fe000000-0000-7000-8000-000000000001', 'protect-secrets', '{"all_users":true,"all_agents":true}', '{"labels":{"env":"prod"}}', '{/etc/shadow,~/.ssh/**}', 'any', 'deny', 'Secrets stay on the host', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000c22', 'fe000000-0000-7000-8000-000000000001', 'app-dir-only', '{"teams":["fe000000-0000-7000-8000-000000000203"]}', '{"resource_ids":["fe000000-0000-7000-8000-000000000303"]}', '{~/app/**}', 'write', 'only', '', 'fe000000-0000-7000-8000-000000000101');

INSERT INTO terminal_rule (id, org_id, name, subjects, resource_selector, mode, created_by) VALUES
('fe000000-0000-7000-8000-000000000c31', 'fe000000-0000-7000-8000-000000000001', 'console-for-support', '{"teams":["fe000000-0000-7000-8000-000000000203"]}', '{"labels":{"env":"staging"}}', 'console', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000c32', 'fe000000-0000-7000-8000-000000000001', 'no-shell-on-db', '{"all_agents":true}', '{"labels":{"role":"db"}}', 'deny', 'fe000000-0000-7000-8000-000000000101');

INSERT INTO mfa_rule (id, org_id, name, subjects, resource_selector, max_age, strength, created_by) VALUES
('fe000000-0000-7000-8000-000000000c41', 'fe000000-0000-7000-8000-000000000001', 'prod-mfa', '{"all_users":true}', '{"labels":{"env":"prod"}}', '15 minutes', 'any', 'fe000000-0000-7000-8000-000000000101');

-- disabled: it would ask approval for every write command
INSERT INTO custom_policy (id, org_id, name, cedar, enabled, created_by) VALUES
('fe000000-0000-7000-8000-000000000c51', 'fe000000-0000-7000-8000-000000000001', 'review-writes', '@obligation("approval") @message("needs review")
forbid (principal, action == Werbot::Action::"ssh.exec", resource)
when { context.classes.contains("write") }
unless { context.approval_granted };', false, 'fe000000-0000-7000-8000-000000000101');

INSERT INTO agent (id, org_id, sponsor_user_id, name, status, limits, created_by, created_at) VALUES
('fe000000-0000-7000-8000-000000000601', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000103', 'deploy-bot', 'active', '{"max_actions":50,"max_duration":3600,"max_concurrent":2}', 'fe000000-0000-7000-8000-000000000103', now() - interval '10 days'),
('fe000000-0000-7000-8000-000000000602', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000105', 'db-helper', 'frozen', '{}', 'fe000000-0000-7000-8000-000000000105', now() - interval '8 days');

INSERT INTO agent_run (id, org_id, agent_id, sponsor_user_id, client, reason, status, actions, max_actions, max_concurrent, expires_at, started_at, ended_at, end_reason) VALUES
('fe000000-0000-7000-8000-000000000701', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000601', 'fe000000-0000-7000-8000-000000000103', 'claude-code', 'Deploy release 2.13', 'ended', 12, 50, 2, now() - interval '2 days', now() - interval '2 days 1 hour', now() - interval '2 days 40 minutes', 'completed'),
('fe000000-0000-7000-8000-000000000702', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000601', 'fe000000-0000-7000-8000-000000000103', 'claude-code', 'Rotate nginx logs', 'ended', 4, 50, 2, now() - interval '1 day', now() - interval '1 day 1 hour', now() - interval '1 day 55 minutes', 'completed'),
('fe000000-0000-7000-8000-000000000703', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000602', 'fe000000-0000-7000-8000-000000000105', 'cursor', 'Explain slow query', 'ended', 3, 100, 1, now() - interval '5 days', now() - interval '5 days 1 hour', now() - interval '5 days 50 minutes', 'killed');

INSERT INTO session (id, org_id, user_id, resource_id, client_ip, started_at, ended_at, end_reason, kind, front, target, bytes_up, bytes_down, command, classes) VALUES
('fe000000-0000-7000-8000-000000000d01', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000103', 'fe000000-0000-7000-8000-000000000301', '192.0.2.10', now() - interval '3 days', now() - interval '3 days' + interval '42 minutes', 'closed', 'terminal', 'ssh', '', 4200, 182000, NULL, NULL),
('fe000000-0000-7000-8000-000000000d02', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000104', 'fe000000-0000-7000-8000-000000000302', '192.0.2.11', now() - interval '50 minutes', now() - interval '20 minutes', 'closed', 'terminal', 'web', '', 1900, 64000, NULL, NULL),
('fe000000-0000-7000-8000-000000000d03', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000103', 'fe000000-0000-7000-8000-000000000303', '192.0.2.10', now() - interval '2 days', now() - interval '2 days' + interval '1 second', 'closed', 'exec', 'ssh', '', 120, 860, 'uptime && df -h /', '{read}'),
('fe000000-0000-7000-8000-000000000d04', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000103', 'fe000000-0000-7000-8000-000000000303', '192.0.2.10', now() - interval '2 days' + interval '5 minutes', now() - interval '2 days' + interval '7 minutes', 'closed', 'exec', 'ssh', '', 300, 12000, './deploy.sh --tag 2.13', '{write}'),
('fe000000-0000-7000-8000-000000000d05', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000106', 'fe000000-0000-7000-8000-000000000303', '198.51.100.7', now() - interval '1 day', now() - interval '1 day' + interval '30 minutes', 'idle_timeout', 'terminal', 'web', '', 800, 23000, NULL, NULL),
('fe000000-0000-7000-8000-000000000d06', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000105', 'fe000000-0000-7000-8000-000000000306', '192.0.2.20', now() - interval '6 hours', now() - interval '5 hours', 'closed', 'stream', 'ssh', '10.0.2.21:5432', 52000, 910000, NULL, NULL),
('fe000000-0000-7000-8000-000000000d07', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000107', 'fe000000-0000-7000-8000-000000000305', '203.0.113.5', now() - interval '4 days', now() - interval '4 days' + interval '3 minutes', 'terminated', 'terminal', 'ssh', '', 90, 2100, NULL, NULL),
('fe000000-0000-7000-8000-000000000d08', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000101', 'fe000000-0000-7000-8000-000000000304', '192.0.2.1', now() - interval '12 hours', now() - interval '11 hours', 'closed', 'terminal', 'ssh', '', 6100, 240000, NULL, NULL);

INSERT INTO host_join_token (id, org_id, name, token_hash, labels, uses, max_uses, expires_at, revoked_at, created_by, created_at) VALUES
('fe000000-0000-7000-8000-000000000e01', 'fe000000-0000-7000-8000-000000000001', 'ci-runners', sha256('fixture-token-1'), '{"env":"ci"}', 3, 10, now() + interval '20 hours', NULL, 'fe000000-0000-7000-8000-000000000101', now() - interval '4 hours'),
('fe000000-0000-7000-8000-000000000e02', 'fe000000-0000-7000-8000-000000000001', 'old-batch', sha256('fixture-token-2'), '{}', 1, NULL, now() - interval '2 days', NULL, 'fe000000-0000-7000-8000-000000000101', now() - interval '3 days'),
('fe000000-0000-7000-8000-000000000e03', 'fe000000-0000-7000-8000-000000000001', 'leaked', sha256('fixture-token-3'), '{"env":"prod"}', 0, 1, now() + interval '1 day', now() - interval '1 hour', 'fe000000-0000-7000-8000-000000000102', now() - interval '5 hours');

-- ── more of everything: full lists, two and more pages where the UI pages (sessions, audit: 50 a page) ──

-- members user08..user20
INSERT INTO users (id, email, login, name, password_hash, created_at)
SELECT ('fe000000-0000-7000-8000-000000000' || n)::uuid, 'user' || substr(n::text, 2) || '@example.com', 'user' || substr(n::text, 2),
       (ARRAY['Frank Ocean','Grace Hopper','Heidi Klum','Ivan Drago','Judy Garland','Kurt Cobain','Lana Turner','Mallory Knox','Niko Bellic','Oscar Wilde','Peggy Olson','Quentin Coldwater','Rupert Giles'])[n - 107],
       '$argon2id$v=19$m=65536,t=3,p=2$d2VyYm90LWZpeHR1cmVzIQ$+Q53FPSi33t1J9qcG2uvKmbHJRncudDu8fzsceElO+k', now() - (n || ' days')::interval / 6
FROM generate_series(108, 120) n;

INSERT INTO membership (org_id, user_id, role)
SELECT 'fe000000-0000-7000-8000-000000000001', ('fe000000-0000-7000-8000-000000000' || n)::uuid, CASE WHEN n = 108 THEN 'admin' ELSE 'member' END
FROM generate_series(108, 120) n;

INSERT INTO team (id, org_id, name) VALUES
('fe000000-0000-7000-8000-000000000204', 'fe000000-0000-7000-8000-000000000001', 'security'),
('fe000000-0000-7000-8000-000000000205', 'fe000000-0000-7000-8000-000000000001', 'qa');

INSERT INTO team_member (team_id, org_id, user_id)
SELECT 'fe000000-0000-7000-8000-000000000204'::uuid, 'fe000000-0000-7000-8000-000000000001'::uuid, ('fe000000-0000-7000-8000-000000000' || n)::uuid FROM generate_series(108, 112) n
UNION ALL
SELECT 'fe000000-0000-7000-8000-000000000205'::uuid, 'fe000000-0000-7000-8000-000000000001'::uuid, ('fe000000-0000-7000-8000-000000000' || n)::uuid FROM generate_series(113, 120) n;

-- pending invites (their tokens are unusable: only hashes are stored)
INSERT INTO one_time_token (token_hash, kind, org_id, email, role, expires_at, created_at) VALUES
(sha256('fixture-invite-1'), 'invite', 'fe000000-0000-7000-8000-000000000001', 'new.dev@example.com', 'member', now() + interval '6 days', now() - interval '1 day'),
(sha256('fixture-invite-2'), 'invite', 'fe000000-0000-7000-8000-000000000001', 'contractor@example.org', 'member', now() + interval '2 days', now() - interval '5 days'),
(sha256('fixture-invite-3'), 'invite', 'fe000000-0000-7000-8000-000000000001', 'cto@example.com', 'admin', now() + interval '7 days', now() - interval '2 hours');

-- presets and a resource made from one
INSERT INTO resource_preset (id, org_id, name, base_type, display_name, icon, default_ports, category, launch_hint, created_by) VALUES
('fe000000-0000-7000-8000-000000000401', 'fe000000-0000-7000-8000-000000000001', 'grafana', 'tcp', 'Grafana', '', '[{"port":3000,"end_port":0}]', 'applications', 'Open http://localhost:3000', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000402', 'fe000000-0000-7000-8000-000000000001', 'rdp', 'tcp', 'Remote Desktop', '', '[{"port":3389,"end_port":0}]', 'desktops', '', 'fe000000-0000-7000-8000-000000000101');

INSERT INTO resource (id, org_id, name, type, category, config, preset_id) VALUES
('fe000000-0000-7000-8000-000000000309', 'fe000000-0000-7000-8000-000000000001', 'grafana', 'tcp', 'applications', '{"host":"10.0.4.5","ports":[{"port":3000}]}', 'fe000000-0000-7000-8000-000000000401');

-- srv-01..srv-12
INSERT INTO resource (id, org_id, name, type, category, config)
SELECT ('fe000000-0000-7000-8000-0000000003' || lpad(n::text, 2, '0'))::uuid, 'fe000000-0000-7000-8000-000000000001', 'srv-' || lpad((n - 9)::text, 2, '0'), 'ssh', 'servers',
       jsonb_build_object('host', '10.0.9.' || n, 'port', 22, 'login', 'ubuntu')
FROM generate_series(10, 21) n;

INSERT INTO resource_label (resource_id, org_id, key, value)
SELECT ('fe000000-0000-7000-8000-0000000003' || lpad(n::text, 2, '0'))::uuid, 'fe000000-0000-7000-8000-000000000001', 'env', (ARRAY['prod','staging','dev'])[n % 3 + 1]
FROM generate_series(10, 21) n;

-- 130 finished sessions: three pages
INSERT INTO session (id, org_id, user_id, resource_id, client_ip, started_at, ended_at, end_reason, kind, front, target, bytes_up, bytes_down, command, classes)
SELECT ('fe000000-0000-7000-8000-0000001' || lpad(n::text, 5, '0'))::uuid, 'fe000000-0000-7000-8000-000000000001',
       ('fe000000-0000-7000-8000-000000000' || (101 + n % 12))::uuid,
       ('fe000000-0000-7000-8000-00000000030' || (1 + n % 8))::uuid,
       ('192.0.2.' || (n % 250 + 1))::inet,
       now() - n * interval '47 minutes',
       now() - n * interval '47 minutes' + (1 + n * 7 % 90) * interval '1 minute',
       (ARRAY['closed','closed','closed','idle_timeout','terminated','max_duration'])[n % 6 + 1],
       k.kind, (ARRAY['ssh','web'])[n % 2 + 1], '', 200 + n * 37, 5000 + n * 911,
       CASE WHEN k.kind = 'exec' THEN (ARRAY['uptime','df -h /','systemctl restart nginx','rm -rf /tmp/cache','sudo apt upgrade','cat /etc/hosts'])[n % 6 + 1] END,
       CASE WHEN k.kind = 'exec' THEN (ARRAY['{read}','{read}','{write}','{destructive}','{privilege}','{read}'])[n % 6 + 1]::text[] END
FROM generate_series(1, 130) n
CROSS JOIN LATERAL (SELECT (ARRAY['terminal','terminal','exec','terminal','exec'])[n % 5 + 1] AS kind) k;

-- 160 audit events: four pages. They stay in the current month: older months have no partition.
INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, target_type, target_id, ip, data, created_at)
SELECT 'fe000000-0000-7000-8000-000000000001', CASE WHEN t.kind = 'user' THEN ('fe000000-0000-7000-8000-000000000' || (101 + n % 12))::uuid END, t.kind, t.action, t.target_type, t.target_id,
       ('192.0.2.' || (n % 250 + 1))::inet, '{}', greatest(now() - n * interval '17 minutes', date_trunc('month', now()) + n * interval '1 second')
FROM generate_series(1, 160) n
CROSS JOIN LATERAL (SELECT * FROM (VALUES
	(0, 'user', 'auth.login', 'user', 'fe000000-0000-7000-8000-000000000103'),
	(1, 'user', 'session.start', 'session', 'fe000000-0000-7000-8000-000000000d01'),
	(2, 'user', 'session.end', 'session', 'fe000000-0000-7000-8000-000000000d01'),
	(3, 'user', 'resource.update', 'resource', 'fe000000-0000-7000-8000-000000000301'),
	(4, 'user', 'access.request.create', 'approval', 'fe000000-0000-7000-8000-000000000901'),
	(5, 'user', 'access.request.approve', 'approval', 'fe000000-0000-7000-8000-000000000902'),
	(6, 'gateway', 'session.command_denied', 'session', 'fe000000-0000-7000-8000-000000000d04'),
	(7, 'user', 'team.member_add', 'team', 'fe000000-0000-7000-8000-000000000201'),
	(8, 'user', 'access.binding.create', 'resource', 'fe000000-0000-7000-8000-000000000303'),
	(9, 'user', 'auth.logout', 'user', 'fe000000-0000-7000-8000-000000000104'),
	(10, 'user', 'ssh_key.add', 'user', 'fe000000-0000-7000-8000-000000000101'),
	(11, 'user', 'lock.create', 'resource', 'fe000000-0000-7000-8000-000000000305'),
	(12, 'system', 'approval.expire', 'approval', 'fe000000-0000-7000-8000-000000000903'),
	(13, 'user', 'agent.run.start', 'agent', 'fe000000-0000-7000-8000-000000000601'),
	(14, 'user', 'member.invite', 'user', 'fe000000-0000-7000-8000-000000000107'),
	(15, 'gateway', 'session.deny', 'resource', 'fe000000-0000-7000-8000-000000000306')
) v(i, kind, action, target_type, target_id) WHERE v.i = n % 16) t;

-- more requests in every state
INSERT INTO approval (id, org_id, kind, requester_user_id, resource_id, duration, reason, policy_id, status, decided_by, decided_at, comment, expires_at, created_at)
SELECT ('fe000000-0000-7000-8000-0000003' || lpad(n::text, 5, '0'))::uuid, 'fe000000-0000-7000-8000-000000000001', 'access',
       ('fe000000-0000-7000-8000-000000000' || (103 + n % 10))::uuid, ('fe000000-0000-7000-8000-00000000030' || (1 + n % 2))::uuid,
       (1 + n % 4) * interval '1 hour', 'Ticket OPS-' || (2000 + n), 'fe000000-0000-7000-8000-000000000801', st.status,
       CASE WHEN st.status IN ('approved', 'denied') THEN 'fe000000-0000-7000-8000-000000000102'::uuid END,
       CASE WHEN st.status IN ('approved', 'denied') THEN now() - n * interval '3 hours' END, '',
       CASE WHEN st.status = 'pending' THEN now() + interval '40 minutes' ELSE now() - n * interval '3 hours' END,
       now() - n * interval '3 hours' - interval '10 minutes'
FROM generate_series(1, 14) n
CROSS JOIN LATERAL (SELECT (ARRAY['pending','approved','denied','expired','canceled','approved','pending'])[n % 7 + 1] AS status) st;

INSERT INTO lock (id, org_id, target_type, target_id, reason, expires_at, created_by) VALUES
('fe000000-0000-7000-8000-000000000b02', 'fe000000-0000-7000-8000-000000000001', 'user', 'fe000000-0000-7000-8000-000000000110', 'Laptop reported stolen', NULL, 'fe000000-0000-7000-8000-000000000102'),
('fe000000-0000-7000-8000-000000000b03', 'fe000000-0000-7000-8000-000000000001', 'agent', 'fe000000-0000-7000-8000-000000000602', 'Ran DROP on staging', now() + interval '1 day', 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000b04', 'fe000000-0000-7000-8000-000000000001', 'team', 'fe000000-0000-7000-8000-000000000205', 'Code freeze', now() + interval '3 days', 'fe000000-0000-7000-8000-000000000101');

INSERT INTO agent (id, org_id, sponsor_user_id, name, status, limits, created_by, created_at) VALUES
('fe000000-0000-7000-8000-000000000603', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000104', 'log-reader', 'active', '{"max_actions":200}', 'fe000000-0000-7000-8000-000000000104', now() - interval '6 days'),
('fe000000-0000-7000-8000-000000000604', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000108', 'incident-bot', 'active', '{"max_actions":20,"max_duration":900,"max_concurrent":1}', 'fe000000-0000-7000-8000-000000000108', now() - interval '3 days'),
('fe000000-0000-7000-8000-000000000605', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000101', 'release-helper', 'active', '{}', 'fe000000-0000-7000-8000-000000000101', now() - interval '1 day');

-- 30 finished agent runs
INSERT INTO agent_run (id, org_id, agent_id, sponsor_user_id, client, reason, status, actions, max_actions, max_concurrent, expires_at, started_at, ended_at, end_reason)
SELECT ('fe000000-0000-7000-8000-0000002' || lpad(n::text, 5, '0'))::uuid, 'fe000000-0000-7000-8000-000000000001', a.id, a.sponsor_user_id,
       (ARRAY['claude-code','cursor','codex'])[n % 3 + 1], (ARRAY['Check disk usage','Tail error logs','Restart workers','Explain slow query','Rotate certificates'])[n % 5 + 1],
       'ended', n % 17, 50, 2, now() - n * interval '5 hours', now() - n * interval '5 hours' - interval '20 minutes', now() - n * interval '5 hours', (ARRAY['completed','completed','killed','expired'])[n % 4 + 1]
FROM generate_series(1, 30) n
JOIN agent a ON a.id = ('fe000000-0000-7000-8000-00000000060' || (1 + n % 5))::uuid;

-- CLI sessions of the owner, an agent profile of deploy-bot
INSERT INTO cli_session (id, org_id, user_id, client_id, hostname, ip, refresh_hash, created_at, last_used_at, expires_at, absolute_expires_at, agent_id, idp_bound) VALUES
('fe000000-0000-7000-8000-000000000e11', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000101', 'werbot-cli', 'olivia-mbp', '192.0.2.1', sha256('fixture-cli-1'), now() - interval '2 days', now() - interval '1 hour', now() + interval '5 days', now() + interval '28 days', NULL, false),
('fe000000-0000-7000-8000-000000000e12', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000101', 'werbot-cli', 'build-box', '192.0.2.50', sha256('fixture-cli-2'), now() - interval '6 days', now() - interval '3 days', now() + interval '1 day', now() + interval '24 days', NULL, false),
('fe000000-0000-7000-8000-000000000e13', 'fe000000-0000-7000-8000-000000000001', 'fe000000-0000-7000-8000-000000000103', 'werbot-cli', 'ci-runner-1', '192.0.2.60', sha256('fixture-cli-3'), now() - interval '1 day', now() - interval '2 hours', now() + interval '6 days', now() + interval '29 days', 'fe000000-0000-7000-8000-000000000601', false);

-- enrolled SSH hosts: one expiring soon, one revoked
INSERT INTO ssh_host (id, org_id, hostname, principals, host_key, host_key_fingerprint, cert_serial, cert_expires_at, ca_generation, last_renewed_at, resource_id, join_token_id, revoked_at, enrolled_at) VALUES
('fe000000-0000-7000-8000-000000000e21', 'fe000000-0000-7000-8000-000000000001', 'web-01', '{web-01.internal,10.0.1.11}', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKD1xYT0/RPYNZPk+SxW4s7vMLyKhpIu1mIm+QRPSetN', 'SHA256:ieHG6yXfad0vVSWgFMegXHxTolcX10zQR8xFjCcRapY', 1001, now() + interval '25 days', 1, now() - interval '5 days', 'fe000000-0000-7000-8000-000000000301', 'fe000000-0000-7000-8000-000000000e01', NULL, now() - interval '20 days'),
('fe000000-0000-7000-8000-000000000e22', 'fe000000-0000-7000-8000-000000000001', 'web-02', '{web-02.internal,10.0.1.12}', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAII1CS6rrvdK52x/VrxsZewsgdLnam++6UevoHttRwmc8', 'SHA256:d0drisZPqzZIhe2C6VgG292iYiuQ6LqPq7m911LjP9o', 1002, now() + interval '3 days', 1, now() - interval '27 days', 'fe000000-0000-7000-8000-000000000302', 'fe000000-0000-7000-8000-000000000e01', NULL, now() - interval '27 days'),
('fe000000-0000-7000-8000-000000000e23', 'fe000000-0000-7000-8000-000000000001', 'ci-runner-1', '{ci-runner-1.internal}', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHn0RBJfVxZheXR7Z4M8/6Bw2y6Wo3m3nVYlFu9tsTDx', 'SHA256:zd4inI73WWZidiyNCzTkXnctmfYOqbeFj+qiaGflRc8', 1003, now() + interval '29 days', 1, now() - interval '1 day', NULL, 'fe000000-0000-7000-8000-000000000e01', NULL, now() - interval '1 day'),
('fe000000-0000-7000-8000-000000000e24', 'fe000000-0000-7000-8000-000000000001', 'old-db', '{old-db.internal}', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIG0/J3eVqBkERmDRv9Pge3D6vYO0QopujgPYsOQJTXlO', 'SHA256:hnowpWYs2tSGmQYXGrCPRX2k2NkyJYJpDZ8AuGbVKqw', 1004, now() + interval '10 days', 1, now() - interval '20 days', NULL, 'fe000000-0000-7000-8000-000000000e02', now() - interval '2 days', now() - interval '40 days'),
('fe000000-0000-7000-8000-000000000e25', 'fe000000-0000-7000-8000-000000000001', 'bastion', '{bastion.internal}', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFldOT6yHCTooj8d4EzqpzDTR5FHmcQyvz5ivi+GdStg', 'SHA256:gzkGB8wz9nv6U8CY0aoMGk5Cq2InbKGuPX9jZu1azs0', 1005, now() + interval '18 days', 1, now() - interval '12 days', 'fe000000-0000-7000-8000-000000000304', NULL, NULL, now() - interval '12 days');

-- audit export: a disabled webhook and a failing one (it points at a closed local port)
INSERT INTO audit_sink (id, org_id, name, kind, format, categories, config, enabled, last_error, failing_since, created_by) VALUES
('fe000000-0000-7000-8000-000000000e31', 'fe000000-0000-7000-8000-000000000001', 'siem-webhook', 'webhook', 'ocsf', '{audit,sessions}', '{"url":"https://siem.example.com/werbot"}', false, NULL, NULL, 'fe000000-0000-7000-8000-000000000101'),
('fe000000-0000-7000-8000-000000000e32', 'fe000000-0000-7000-8000-000000000001', 'local-collector', 'otlp', 'native', '{audit,sessions,queries,tool_calls}', '{"url":"https://127.0.0.1:9/v1/logs"}', true, 'connection refused', now() - interval '2 hours', 'fe000000-0000-7000-8000-000000000101');

-- a secret store with workload identity login (no sealed secret)
INSERT INTO secret_store (id, org_id, name, kind, address, namespace, kv_mounts, auth_method, auth_config, created_by) VALUES
('fe000000-0000-7000-8000-000000000e41', 'fe000000-0000-7000-8000-000000000001', 'vault-prod', 'vault', 'https://vault.example.com:8200', 'ops', '{"secret":2}', 'jwt', '{"role":"werbot"}', 'fe000000-0000-7000-8000-000000000101');

-- members joined when their accounts were made
UPDATE membership ms SET created_at = u.created_at FROM users u
WHERE ms.user_id = u.id AND ms.org_id = 'fe000000-0000-7000-8000-000000000001';

-- +goose Down
-- resources first: resource → gateway is ON DELETE RESTRICT
DELETE FROM resource WHERE org_id = 'fe000000-0000-7000-8000-000000000001';
DELETE FROM organization WHERE id = 'fe000000-0000-7000-8000-000000000001';
DELETE FROM users WHERE id::text LIKE 'fe000000-%';
