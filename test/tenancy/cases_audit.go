package tenancy

func init() {
	autos("SessionService", "GetSession", "ListSessions", "ModerateSession", "VerifyRecording")
	Case("/werbot.v1.SessionService/TerminateSession", AutoWith(`{"reason": "t"}`))

	autos("AuditService", "GetEvent", "ListEvents")

	autos("AuditSinkService", "Delete", "List", "ListSinkKinds", "Test")
	Case("/werbot.v1.AuditSinkService/Create", AutoWith(`{"sink": {"name": "t", "kind": "webhook", "format": "native",
		"categories": ["audit"], "config": {"url": "https://sink.example.test/hook"}}}`))
	// The fixture's sink has no secret, which a webhook needs.
	Case("/werbot.v1.AuditSinkService/Update", AutoWith(`{"sink": {"name": "t", "kind": "webhook", "format": "native",
		"categories": ["audit"], "config": {"url": "https://sink.example.test/hook"}},
		"secret": "whsec_dGVuYW5jeS10ZXN0LXdlYmhvb2stc2lnbmluZy1rZXk="}`))
	Case("/werbot.v1.AuditSinkService/Reset", AutoWith(`{"from": "2026-01-01T00:00:00Z"}`))

	autos("SecretStoreService", "DeleteSecretStore", "ListSecretStoreKinds", "ListSecretStores")
	Case("/werbot.v1.SecretStoreService/GetWorkloadIdentity", spec{seed: caOf(false), answer: caNotB}.run)
	Case("/werbot.v1.SecretStoreService/CreateSecretStore", AutoWith(`{"name": "t", "kind": "vault",
		"address": "https://vault.example.test", "authMethod": "jwt", "authConfig": {"role": "werbot"}}`))
	Case("/werbot.v1.SecretStoreService/UpdateSecretStore", AutoWith(`{"address": "https://vault.example.test",
		"authMethod": "jwt", "authConfig": {"role": "werbot"}}`))
}
