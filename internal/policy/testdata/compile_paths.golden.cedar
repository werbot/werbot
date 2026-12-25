@id("binding:019a0000-0000-7000-8000-000000000004")
permit (principal == Werbot::User::"019a0000-0000-7000-8000-000000000001", action, resource)
when { [Werbot::Resource::"019a0000-0000-7000-8000-000000000003", Werbot::Resource::"019a0000-0000-7000-8000-00000000000a"].contains(resource) };

@id("path:019a0000-0000-7000-8000-0000000000e1")
@message("No /etc")
forbid (principal, action in [Werbot::Action::"ssh.exec", Werbot::Action::"sftpy.sftp", Werbot::Action::"ssh.sftp"], resource)
when { (principal in [Werbot::Team::"019a0000-0000-7000-8000-000000000002"] || (principal is Werbot::Agent && principal.sponsor in [Werbot::Team::"019a0000-0000-7000-8000-000000000002"])) && [Werbot::Resource::"019a0000-0000-7000-8000-000000000003"].contains(resource) && context.path_hits.contains("019a0000-0000-7000-8000-0000000000e1") };

@id("path:019a0000-0000-7000-8000-0000000000e2")
@obligation("approval")
forbid (principal, action in [Werbot::Action::"ssh.exec", Werbot::Action::"sftpy.sftp", Werbot::Action::"ssh.sftp"], resource)
when { (principal in [Werbot::User::"019a0000-0000-7000-8000-000000000001", Werbot::User::"019a0000-0000-7000-8000-000000000005"] || (principal is Werbot::Agent && principal.sponsor in [Werbot::User::"019a0000-0000-7000-8000-000000000001", Werbot::User::"019a0000-0000-7000-8000-000000000005"])) && [Werbot::Resource::"019a0000-0000-7000-8000-000000000003"].contains(resource) && context.path_hits.contains("019a0000-0000-7000-8000-0000000000e2") }
unless { context.approval_granted };

@id("path:019a0000-0000-7000-8000-0000000000e3")
@message("path outside allowed folders")
forbid (principal, action in [Werbot::Action::"ssh.exec", Werbot::Action::"sftpy.sftp", Werbot::Action::"ssh.sftp"], resource)
when { principal is Werbot::User && [Werbot::Resource::"019a0000-0000-7000-8000-000000000003"].contains(resource) && context.path_outside.contains("019a0000-0000-7000-8000-0000000000e3") };

@id("terminal:019a0000-0000-7000-8000-0000000000f1")
@obligation("console")
forbid (principal, action in [Werbot::Action::"ssh.shell"], resource)
when { principal in [Werbot::User::"019a0000-0000-7000-8000-000000000001"] && [Werbot::Resource::"019a0000-0000-7000-8000-000000000003", Werbot::Resource::"019a0000-0000-7000-8000-00000000000a"].contains(resource) }
unless { context.console };

@id("terminal:019a0000-0000-7000-8000-0000000000f1:deny")
forbid (principal, action in [Werbot::Action::"rawterm.shell"], resource)
when { principal in [Werbot::User::"019a0000-0000-7000-8000-000000000001"] && [Werbot::Resource::"019a0000-0000-7000-8000-000000000003", Werbot::Resource::"019a0000-0000-7000-8000-00000000000a"].contains(resource) };

@id("terminal:019a0000-0000-7000-8000-0000000000f2")
forbid (principal, action in [Werbot::Action::"rawterm.shell", Werbot::Action::"ssh.shell"], resource)
when { principal in [Werbot::Team::"019a0000-0000-7000-8000-000000000002"] && [Werbot::Resource::"019a0000-0000-7000-8000-000000000003", Werbot::Resource::"019a0000-0000-7000-8000-00000000000a"].contains(resource) };

@id("blocklist")
forbid (principal, action, resource) when { context.ip_blocked };

@id("preset:approval")
@obligation("approval")
forbid (principal, action in [Werbot::Action::"elasticsearch.query", Werbot::Action::"mongodb.query", Werbot::Action::"mysql.query", Werbot::Action::"postgres.query", Werbot::Action::"redis.query", Werbot::Action::"site.query"], resource)
when { resource has approval_classes && context.classes.containsAny(resource.approval_classes) }
unless { context.approval_granted };

@id("agent:baseline:connect")
permit (principal is Werbot::Agent, action in [Werbot::Action::"ssh.connect"], resource)
when { context.kind == "exec" };

@id("agent:baseline:read")
permit (principal is Werbot::Agent, action in [Werbot::Action::"ssh.exec"], resource)
when { ["read"].containsAll(context.classes) };

@id("agent:baseline:dangerous")
forbid (principal is Werbot::Agent, action, resource)
when { context.classes.containsAny(["destructive", "secrets", "egress"]) };

@id("agent:baseline:terminal")
forbid (principal is Werbot::Agent, action, resource)
when { context.kind == "terminal" };

@id("agent:baseline:sftp")
forbid (principal is Werbot::Agent, action in [Werbot::Action::"sftpy.sftp", Werbot::Action::"ssh.sftp"], resource);

@id("agent:baseline:remote_forward")
forbid (principal is Werbot::Agent, action in [Werbot::Action::"ssh.remote_forward"], resource);

@id("agent:baseline:db_connect")
permit (principal is Werbot::Agent, action in [Werbot::Action::"elasticsearch.connect", Werbot::Action::"mongodb.connect", Werbot::Action::"mysql.connect", Werbot::Action::"postgres.connect", Werbot::Action::"redis.connect"], resource)
when { (context.kind == "stream" || context.kind == "") && resource has agent_readonly && resource.agent_readonly };

@id("agent:baseline:db_read")
permit (principal is Werbot::Agent, action in [Werbot::Action::"elasticsearch.query", Werbot::Action::"mongodb.query", Werbot::Action::"mysql.query", Werbot::Action::"postgres.query", Werbot::Action::"redis.query"], resource)
when { ["read"].containsAll(context.classes) };

@id("agent:baseline:db_readonly")
forbid (principal is Werbot::Agent, action in [Werbot::Action::"elasticsearch.connect", Werbot::Action::"mongodb.connect", Werbot::Action::"mysql.connect", Werbot::Action::"postgres.connect", Werbot::Action::"redis.connect", Werbot::Action::"elasticsearch.query", Werbot::Action::"mongodb.query", Werbot::Action::"mysql.query", Werbot::Action::"postgres.query", Werbot::Action::"redis.query"], resource)
unless { resource has agent_readonly && resource.agent_readonly };

@id("agent:baseline:mcp_connect")
permit (principal is Werbot::Agent, action in [Werbot::Action::"mcp.connect"], resource)
when { context.kind == "stream" || context.kind == "" };

@id("agent:baseline:mcp_read")
permit (principal is Werbot::Agent, action in [Werbot::Action::"mcp.call"], resource)
when { ["read"].containsAll(context.classes) };

@id("agent:baseline:l3_connect")
permit (principal is Werbot::Agent, action in [Werbot::Action::"site.connect"], resource)
when { ["http", "stream", ""].contains(context.kind) };

@id("agent:baseline:l3_read")
permit (principal is Werbot::Agent, action in [Werbot::Action::"site.query"], resource)
when { context.classes == ["read"] };

@id("agent:baseline:frozen")
forbid (principal is Werbot::Agent, action, resource)
when { principal.status == "frozen" };

