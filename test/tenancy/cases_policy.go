package tenancy

func init() {
	autos("PolicyService", "DeleteClassRule", "DeleteCommandRule", "DeleteCustomPolicy", "DeleteMFARule", "DeletePathRule",
		"DeleteTerminalRule", "GetResourceRules", "ListClassRules", "ListCommandRules", "ListCustomPolicies", "ListMFARules",
		"ListPathRules", "ListTerminalRules", "SetResourceRules")
	for proc, tmpl := range map[string]string{
		"CheckAccess":        `{"ip": "10.0.0.1"}`,
		"TestCommand":        `{"userId": "", "command": "ls"}`,
		"CreateClassRule":    `{"pattern": "t", "classes": ["read"]}`,
		"CreateCommandRule":  `{"name": "t", "subjects": {"allUsers": true}, "classes": ["read"], "effect": "deny"}`,
		"UpdateCommandRule":  `{"name": "t", "subjects": {"allUsers": true}, "classes": ["read"], "effect": "deny"}`,
		"CreateCustomPolicy": `{"name": "t", "cedar": "permit(principal, action, resource);"}`,
		"UpdateCustomPolicy": `{"name": "t", "cedar": "permit(principal, action, resource);"}`,
		"CreateMFARule":      `{"name": "t", "subjects": {"allUsers": true}, "maxAge": "300s", "strength": "any"}`,
		"UpdateMFARule":      `{"name": "t", "subjects": {"allUsers": true}, "maxAge": "300s", "strength": "any"}`,
		"CreatePathRule":     `{"name": "t", "subjects": {"allUsers": true}, "paths": ["/etc"], "access": "write", "effect": "deny"}`,
		"UpdatePathRule":     `{"name": "t", "subjects": {"allUsers": true}, "paths": ["/etc"], "access": "write", "effect": "deny"}`,
		"CreateTerminalRule": `{"name": "t", "subjects": {"allUsers": true}, "mode": "deny"}`,
	} {
		Case("/werbot.v1.PolicyService/"+proc, AutoWith(tmpl))
	}

	autos("ApprovalPolicyService", "DeleteApprovalPolicy", "ListApprovalPolicies")
	Case("/werbot.v1.ApprovalPolicyService/CreateApprovalPolicy", AutoWith(`{"name": "t", "mode": "manual", "requesters": {"allUsers": true}}`))
	Case("/werbot.v1.ApprovalPolicyService/UpdateApprovalPolicy", AutoWith(`{"name": "t", "mode": "manual", "requesters": {"allUsers": true}}`))

	autos("LockService", "DeleteLock", "ListLocks")
	Case("/werbot.v1.LockService/CreateLock", AutoWith(`{"targetType": "user", "reason": "t"}`))
}
