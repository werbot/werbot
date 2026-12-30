# Go SDK
Status: v1 (frozen)

The `sdk` packages are the contract between the Werbot core and the modules built into a server binary (Werbot Enterprise is such a build, [enterprise.md](enterprise.md)). They are licensed Apache-2.0 (`sdk/LICENSE`); the core is AGPL-3.0. From the first release that carries this page the packages below are frozen for `1.x`: a minor release only adds to them ([Compatibility](#compatibility)). A module is a Go package that calls `Register` in `init` and is linked into a binary that runs `werbot.Main` (`pkg/werbot`, [api-stability.md](api-stability.md#go-packages)).

## Packages

| Package | Holds | Imports |
| --- | --- | --- |
| `github.com/werbot/werbot/sdk` | the module registry, `Host`, `GatewayHost`, the service and extension interfaces and their types | stdlib, `pgx`, `uuid`, `x/crypto/ssh`, `sdk/*` |
| `github.com/werbot/werbot/sdk/gateway` | the session types of gateway hooks, `GateControl`, `ClientTLS` | stdlib, `uuid` |
| `github.com/werbot/werbot/sdk/secrets` | the secret store registry and contract | stdlib |
| `github.com/werbot/werbot/sdk/audit` | the audit sink record and transport | stdlib, `uuid` |
| `github.com/werbot/werbot/sdk/recordings` | the recording lock contract | stdlib, `uuid` |
| `github.com/werbot/werbot/sdk/sdktest` | fakes for module tests ([Testing modules](#testing-modules)); outside the freeze | |

There is no `sdk/connector` package: connectors are part of the core ([connectors.md](connectors.md)).

## Modules

- `Module`: `Name` (at most 31 bytes, `^[a-z](_?[a-z0-9])*$`, unique; the module queue is `ee_<Name>`), `Features` (the grant of the module is the OR of their grants; empty means an OSS module, always granted), `Migrations` (a `migrations/` directory of goose SQL files, applied at every start with the version table `goose_db_version_ee_<Name>`, also without a license; tables start with `ee_`), `Workers` (0 means 2), `MailTemplates` (registered as `<Name>.<key>`), `Init` (not nil) and `InitGateway` (nil: a server-only module; its ctx lives until the gateway stops). `Module.Feature` is deprecated: a non-empty value joins `Features`.
- A migration may put a trigger on a core table. The module then fixes the `search_path` of the trigger function, keeps the function cheap and drops the trigger in its down step. A core change of the column has to consider the trigger.
- `Register(m)` panics on a duplicate or invalid name, a missing `Init` and an unknown feature; `Modules()` returns the registered modules sorted by name. `RegisterUI(fsys)` registers the web UI overlay once; `UI()` returns it or nil.
- `Host.Handle` mounts a handler only from `Init`, on `/werbot.ee.v1.<Service>/` (Connect) or `/api/ee/<Name>/` (HTTP). The prefixes belong to modules; the services and routes under them are not part of this contract.
- Job kinds are `<Name>.<kind>` and share River's kind namespace with the core: a kind the core uses (`license.check`, `license.usage`, `notify.channel`) fails `Init`.
- `Jobs.Insert` args name the job's organization in the JSON key `org_id` (a non-nil uuid); its worker runs in that organization, as with `Host.WithOrg`. Only the kinds of `Jobs.Periodic` run over the whole installation without one; any other is refused (`sdk: job args without org`).
- `Mail` (with `MailTemplate` text and HTML) is queued with `Host.Mail` in a transaction and sent only if it commits. `AuditEvent` is written with `Host.Audit` in the module's transaction, with the client address of the request unless `HideIP` is set. `InsertOpts` tunes `Jobs.Insert` (`ScheduledAt`, `MaxAttempts`, and `Priority`: of the jobs that wait on the module queue, 1 runs first and 4 last; 0 is 1, another number is refused).
- `Implemented` (and `gateway.Implemented`, `recordings.Implemented`, `secrets.Implemented`) is embedded by the Werbot implementations of the interfaces in [Implemented by Werbot](#implemented-by-werbot) and by test fakes of them.

## Licensing

- `Feature` keys (`Features()` lists them): `FeatureSAML`, `FeatureLDAP`, `FeatureSCIM`, `FeatureSSF`, `FeatureApprovalChains`, `FeatureOnCall`, `FeatureChatOps`, `FeatureITSM`, `FeatureSIEM`, `FeatureCloudSecrets`, `FeatureDynamicDBUsers`, `FeatureRotation`, `FeatureModeratedSessions`, `FeaturePIIMasking`, `FeatureWORM`, `FeatureKMS`, `FeatureAccessReviews`, `FeatureComplianceReports`, `FeaturePolicySimulation`, `FeatureAIAssistant`, `FeatureCloud`, `FeatureMSP`.
- `Grant` is what the license, or with `Host.Grant` the plan of an organization within it, allows for a feature (`Host.License`, `Host.Grant`, `GatewayHost.License`): `Enforce` (the feature works: protections and background work run) and `Configure` (its settings may change; false once the grace period ends). `PlanUnknown` is set by `Host.Grant` alone ([below](#organizations-grants-plans-limits)). `Host.Entitled` is deprecated: `Entitled(f)` is `License(Feature(f)).Enforce`.
- No grant, no background work: a module without a grant registers its handlers (they answer `PermissionDenied` `feature not licensed`) but starts no jobs, subscriptions, connections or goroutines. `Host.OnLicenseChange` (from `Init`) runs after every license change; the core starts and stops `Jobs.Periodic` work and leaders itself.
- An RPC that changes settings carries the method option `(werbot.ee.v1.mutating) = true`: while the license is expired (`Configure` false) the core answers it `FailedPrecondition` `license expired` before the handler. Deleting and disabling stay allowed: such methods have no option and check `Configure` in the handler (narrowing only, [enterprise.md](enterprise.md#states)). For an organization that is suspended or waits for its deletion the core serves only `Get` and `List` methods, whatever the option says; the exceptions are the methods of `SignupService` and `CloudOperatorService` that the core names one by one ([enterprise.md](enterprise.md#suspended-and-deleted-organizations)).
- An RPC that reads or removes settings may carry `(werbot.ee.v1.without_feature) = true`: the core then also serves it to an organization whose plan lacks the feature, as long as the license grants the module. `Host.Grant` is empty in that case, and the handler must only read or remove. The core decides per module: in a module with several features the handler asks `Host.License` for the feature of the method itself. The option opens no HTTP path, and it has no effect on a method that is `mutating` too.
- An RPC that a person of support may call carries `(werbot.ee.v1.support) = true`. The core answers every other method of a module, and every `/api/ee/` path but the public SAML metadata, with `not allowed for support access` before the handler. Leave the option out when the method changes something, decides for the customer, returns content of sessions or sends data out. `sdk.Principal` does not say that the caller is support.

## Organizations: grants, plans, limits

The license says what the installation may do, a plan what one organization may use of it. Without a source of plans (`Host.AddOrgPlans`) every organization may use all the license grants, without limits. The source reports a change with NOTIFY `werbot_org_plan_changed` (payload: the organization id, or `*`).

- Use `Host.Grant(ctx, orgID, f)` for what you do for one organization: the license's grant of `f` if the plan of `orgID` has `f`, else nothing (`uuid.Nil` gets nothing too). A frozen plan turns `Configure` off. So does a plan the core could not read and never saw, which leaves `Enforce` on and sets `PlanUnknown`: the license alone decides then. Periodic work that ends access or deletes puts that organization off to its next run while `PlanUnknown` is set; a last known plan, also a frozen one, does not set it, and neither does a server without a source of plans. Call it before you open a transaction: a plan that is not cached takes up to 2 s.
- Use `Host.License(f)` for the installation: what is not done for one organization.
- Before a handler runs, the core checks the plan of the caller's organization (`Auth().Principal`). On a public path there may be no caller; then the core checks only the license, and the handler calls `Grant` once it knows the organization. A caller signed in to one organization is checked against that one, also on a public path of another.
- At its extension points the core asks the grant of the organization the work belongs to: approval rules and hooks, approval channels, `List`, `Finish`, `Password` and `StaleLinks` of an auth connector, session hooks, policy context providers, text maskers, session requirements, snapshot parts, gateway calls and reports (the organization of the gateway's pool), audit sinks, secret stores, key stores and the `OnFinish` of recording locks. Gateway hooks follow the grants of the pool's organization in the snapshot. The license alone decides for `Begin` and `Recheck` of an auth connector and for the key of the authorization server in a key store. The core cannot name the organization before `Begin` or `Password`; a connector that knows the organization of its provider asks `Host.Grant` there itself and returns `sdk.ErrNotFound`, as `saml` and `ldap` do. `Held` and `HoldWindows` of recording locks are asked always. For an approval channel the core asks only before `Notify`: `Approvals.Decide` and `AddVote` check no grant of the channel, so a module that takes votes calls `Host.Grant` itself, as the Teams and Telegram modules do.
- A job with `org_id` whose organization has none of the module's features waits: its worker is not called, and the core tries again every hour. The exception is a worker of `Jobs.AddCleanupWorker`: its jobs also run while only the plan lacks the module, whatever the state of the plan; the license must still grant the module. Such a worker undoes or repairs what the module left outside of the database, like a lock on an object, and brings nothing new into it; `Host.Grant` can be empty in it. A job that fails is tried again and dropped after its last attempt (`InsertOpts.MaxAttempts`, 25 by default): what it did not clean up by then stays. Jobs without an organization, leaders, subscriptions and `Host.OnLicenseChange` follow the license.
- `Host.Usage().Active` counts the people and agents active in an organization, and `Host.Limits().Check` says whether a limit of its plan has room: the error is `sdk.ErrLimitReached` (`errors.Is`) when it has none. Refuse the creation on any other error too. Both answer for any organization, so authorize the caller first. `Check` reserves nothing: two calls at the same time can both pass with one place left.
- `Host.Limits().AuditRetention` is how long audit and query events of an organization stay: the shorter of `Host.AuditRetention` and its plan, `0` for ever. It asks the source in every call (at most 2 s). Like `Check` it answers for any organization. Without an answer it is an error: put off what deletes or reports. Work in several steps asks before each one.

To test this, start the server with `werbottest.Options{Plans: &werbottest.PlanMap{}}`: an organization without an entry has every feature and no limits, and `Server.SetPlan` changes one and returns once the server answers by it. `Options.Plans` wins over the source a module adds with `Host.AddOrgPlans`: the server never asks that one. Only `werbottest` can set such a source. A second module that calls `Host.AddOrgPlans` panics (`sdk: OrgPlans already registered`), with or without `Options.Plans`. `Options.Env` gives one server further variables, such as `WERBOT_RECORDINGS_S3_*` for a fake bucket.

## Host services

`Host` is what `Init` gets; every method is usable from `Init` on. "Init only" methods panic when called later.

| Method | Use | Without a grant |
| --- | --- | --- |
| `Host.InOrg`, `Host.InOrgReadOnly`, `Host.System`, `Host.WithOrg` | database transactions under row-level security ([database-roles.md](database-roles.md#for-developers)): `InOrg` works in one organization as the caller (`Auth().Principal`; none: no user; `uuid.Nil` is refused before a transaction); `InOrgReadOnly` is `InOrg` in one `REPEATABLE READ READ ONLY` transaction, for multi-query reads that must see one snapshot; `System` sees every organization and takes only the reason `module:<Name>:<why>` (`why` matches `^[a-z_]{1,32}$`, else `sdk: invalid System reason "<reason>"`); `WithOrg` names the organization of `Approvals.Get`, `Approvals.Decide` and `Approvals.RevokeGrants` outside a request or an organization's job (they use the principal's organization, else this one, else fail; another organization's approval is `ErrNotFound`); `Host.SealOrg` and `Host.OpenOrg` check the organization of `WithOrg` too | work |
| `Host.DB` (deprecated), `Host.Audit`, `Host.Seal`, `Host.Open`, `Host.Logger`, `Host.Metrics`, `Host.WebURL`, `Host.AuditRetention` | the server's pool, which runs as `werbot_app` with an empty organization context, so it reads no organization rows, only tables without row-level security (use `InOrg` or `System`); audit in tx, the server's secret key, logs, `/metrics`, `WERBOT_WEB_URL`, `WERBOT_AUDIT_RETENTION` (0 keeps events forever) | work |
| `Host.SealOrg`, `Host.OpenOrg` | seal and open with the data key of one organization ([organization-data.md](organization-data.md)), for what is stored for that organization | work |
| `Host.Handle`, `Host.Subscribe` (Init only) | mount a handler; NOTIFY on a channel `^[a-z][a-z0-9_]{0,62}$` over the shared LISTEN connection; the payload is not authenticated, the callback must not block | handlers answer `feature not licensed`; subscriptions start with the grant |
| `Host.Held` | whether the server is held: it does nothing by itself until its installation is confirmed ([failure-modes.md](failure-modes.md#a-restored-backup-and-a-copy-of-the-database)). Ask for each request; in `Init` it is false | works |
| `Host.License`, `Host.Entitled`, `Host.OnLicenseChange` | the license's grant of a feature; a callback after license changes | work |
| `Host.Grant`, `Host.Usage`, `Host.Limits` | what one organization may use of a feature (its plan within the license); its active people and agents; whether a limit of its plan has room (advice, not a reservation) and how long its audit events stay | work |
| `Host.Jobs`, `Host.Leader` | River jobs on `ee_<Name>`; a cluster-wide singleton | stopped |
| `Host.Mail`, `Host.Notify`, `Host.NotifyChannels`, `Host.Allow` | mail and NOTIFY after commit; notify every enforced approval channel; a fixed-window rate limit | work |
| `Host.Auth`, `Host.Identity`, `Host.Orgs`, `Host.Approvals`, `Host.Access`, `Host.Policy`, `Host.Credentials`, `Host.Recordings`, `Host.LLM`, `Host.Sessions`, `Host.SearchAudit` | the core services below; `SearchAudit` runs with the caller's rights | work; only licensed code calls them |
| `Host.SafeHTTP` | the client for URLs outside parties name: refuses special-purpose addresses except those the operator lists in `WERBOT_SAFEHTTP_ALLOW` ([configuration.md](configuration.md#private-addresses-for-modules)); link-local, unspecified, multicast and metadata stay refused; no proxy, TLS 1.2+, 30 s, redirects come back as responses | works |
| `Host.IssueWorkloadJWT` | a 5-minute ES256 JWT of the server's OAuth key (JWKS `/oauth/keys`), `sub` `module:<subject>`; refuses an empty audience, `werbot-api` and the public or web URL (`sdk: audience not allowed`), a subject outside `^[a-z0-9][a-z0-9_.:-]{0,127}$` (`sdk: invalid subject`); `sdk: workload jwt not served` without the OAuth key | works |
| `Host.SnapshotChanged`, `Host.KeyStoreInUse` | rebuild the pool snapshots of an organization after commit; whether a CA or OAuth key lives in a key store kind | work |

Seal every secret you store for an organization with `Host.SealOrg(ctx, orgID, …)`: each organization has its own data key, so a value of one does not open for another. `Host.OpenOrg` also opens what `Host.Seal` made, so values stored before keep working, and it never creates a key. A missing or unreadable key is an error, never plain text. The server moves older values by their column names: name the ciphertext `ciphertext` or `<p>ciphertext` (`bytea`) and its key id `key_id` or `<p>key_id` (`text`), in a table with `werbot_org_rls` and `org_id NOT NULL`, and read it with `OpenOrg`: once a value is moved, `Host.Open` answers `secretbox: unknown key id`; a value under other names, or in `text` or `jsonb`, stays under the server's secret key and nothing reports it. Both refuse `uuid.Nil`, and an `orgID` other than the organization of the caller (`Auth().Principal`), or of `Host.WithOrg` or the job: each one present must be `orgID` (`sdk: organization mismatch`), so a caller of A inside `WithOrg(B)` is refused for both. Without any, as in a gateway call, `orgID` alone names it. The first use of a key reads it from the database: it can wait up to 5 s and fail for a time, so an error of `OpenOrg` does not mean "not configured". A module that exchanges a one-time value with an outside service seals a probe first (`SealOrg` of an empty value). Do not call `SealOrg` in a transaction that holds the organization's row `FOR UPDATE`. Keep `Host.Seal` and `Host.Open` (the server's secret key) for what belongs to the installation, and for a value whose organization is known only once it is opened, like an OAuth state.

A handler for [instance admins](organizations.md#instance-admins) calls `Auth.RequireInstanceAdmin` first. A CLI token of an instance admin passes too, so a change also calls `Auth.RequireFreshMFA`. An instance admin who is in the organization through support access passes as well: never give such a method the option `support`. A change also calls `Auth.StillInstanceAdmin(ctx, tx)` as the first step of its `Host.System` transaction: it reads the right again and locks the installation until the end of `tx`, so somebody who lost the right meanwhile changes nothing. Roll back on any error; `busy, try again later` is a lock that was not free in time. `Auth.ClientIP` is the client's address behind the proxies of [`WERBOT_TRUSTED_PROXIES`](configuration.md#behind-a-reverse-proxy).

`Identity.CreateUser` and `Identity.CreateOrganization` make an account and an organization that nobody has yet, for a sign-up of your own. Call them in one `Host.System` transaction with the end of your proof that the person reads the mailbox: the address counts as verified, and the person signs in with the password at once. The account belongs to no organization and is no instance admin; the login comes from the address. `CreateOrganization` makes the account its owner, also where only instance admins may create organizations. The core writes no event for either. It also does not ask whether another organization [verified the domain](sso.md#verified-domains) of the address: refuse such an address yourself when its people must come through their own organization. An address that has an account is `ErrAlreadyExists`, and a name that the core refuses is `ErrInvalidArgument` with a text for the visitor.

Before you mail the link, ask `Identity.AllowLetter(ctx, address)`: a mailbox gets 3 letters an hour and 6 a day from strangers, those of the core included. Ask it last, after your own limits, so that a refused visitor uses up no letters of somebody else, and outside a transaction. Without `true`, send nothing, and answer the visitor as if you had.

Before a change that takes features from an organization, such as a smaller plan, ask `Identity.KeepsOwnerSignIn(ctx, tx, orgID, lost)`: it is `ErrNoOwnerSignIn` when no active owner could sign in without the providers that need the features `lost`. Call `Identity.LearnOwnerPlans` for the organization first: it asks for the plans on which the answer depends, also those of other organizations through which an owner signs in. Then open the `Host.System` transaction inside `Identity.ChangingMembers`, and make the call its first lock, after `Auth.StillInstanceAdmin` if you use that, and before your own rows. Ask about one organization in a transaction. The owners stay as they are until the transaction ends.

To write to the owners of an organization about such a change, call `Identity.MailOwners(ctx, tx, mail, lost, linkOnly)` after `LearnOwnerPlans`, with a template of your own and no recipients. When no active owner could sign in without the features `lost`, the letter to each active owner with a confirmed address has in `url` a link that sets a password once within 72 hours (`linkOnly` sends only these letters); the link is in the letter alone, and the audit of the organization records `auth.password_link`. Show `url` in the body of the template, never in the subject, which mail logs keep.

Open a transaction that calls `Identity.CloseAccess`, `Deprovision`, `Reactivate`, `RevokeSessions`, `Provision` or `KeepsOwnerSignIn` inside `Identity.ChangingMembers(ctx, orgID, …)`, with the context that its function gets: these wait for the locks of others, and only a few of them at once may keep a connection of the pool. When there is no place within 5 s, or a lock is not free within 4 s, the error has the SQLSTATE `55P03` (method `SQLState`), and nothing has changed.

A module that takes access away and tries again when the database is busy calls `CloseAccess` first, in a transaction of its own: it only disables the membership, so the person is out from its commit on. `Deprovision` in the next transaction ends the rest and writes no second event. `Reactivate` and `Provision` answer `ErrRemoving` for a member whose removal is not finished: refuse the request, and say that an owner or admin has to finish the removal.

Disable or delete an identity provider of a module inside `Identity.WithdrawProvider(ctx, orgID, idpID, …)`: it opens the transaction, waits for changes of the owners and is `ErrNoOwnerSignIn` when no active owner could sign in without the provider ([sso.md](sso.md#the-last-provider)). An `AuthConnector` also implements `ProviderLister`, so that its providers count: without it the server cannot tell and refuses, also to change the role of an owner or to remove one, while no owner has a password.

`Identity.Provision` looks up users of the whole installation: call it with the tx of `Host.System("module:<Name>:provision")`. It answers `ErrAlreadyExists` and writes nothing for a user it may not make a member: one outside the organization who never proved the address and has a password or a membership in another organization, even when the organization verified the domain, or, while the organization has not verified the domain, one who belongs to another organization, is an instance admin or has an address under a domain another organization verified. It creates no user under such a domain either ([sso.md](sso.md#provisioning-and-linking)). In a cloud, `Provision` and `ExternalLogin` answer `ErrDomainNotVerified` for everybody but a member while the organization has not verified the domain, with or without an account. `Provision` of a new member and `Reactivate` answer `ErrLimitReached` when the organization's plan has no place left; call `Host.Grant` for the organization before you open the transaction, so that the plan is read by then. In an organization that is not active (suspended, waiting for its deletion or being purged), `Provision` and `ExternalLogin` of a new member, `Reactivate`, `SetTeamMember` and `SetTeamMembers` that add somebody and `ApplyRoleMapping` and `ApplyRoleMappings` that make an admin answer `ErrOrgInactive`. A module that gets it refuses the request for good: the organization may stay like this for weeks. `Deprovision`, `RevokeSessions` and the removal from a team work in every state. In a transaction that also calls `Deprovision` or `RevokeSessions`, call `Provision` and `Reactivate` first, or give them a transaction of their own: after the other two they can deadlock with another change of the members, and PostgreSQL rolls one of the transactions back.

`Host.Orgs` manages the children of a parent organization, which is always the organization of the caller (`Auth().Principal`): `Orgs.Create` makes one and invites its owner, `Orgs.InviteOwner` repeats the invitation while the child has no member, `Orgs.Children` lists them, `Orgs.SetLimit` sets or removes a quota, and `Orgs.Enter` asks for temporary [support access](support-access.md) to one. The caller must be an owner or admin of the parent by an ordinary membership. Call `Auth.RequireFreshMFA` before each change. A child of another parent is `NotFound`, like an unknown id. `Host.Orgs` does not ask for the license or the plan: the RPC around it does, with its feature `FeatureMSP` and the options `mutating` and `without_feature`, so a quota can still be removed after the plan lost the feature. The errors are `*connect.Error`, returned as they are; the core writes the audit events of the child and of the parent.

`GatewayHost` is what `InitGateway` gets: `GatewayHost.License`, `GatewayHost.Logger`, `GatewayHost.Metrics`, `GatewayHost.SnapshotPart` (the module's part of the last snapshot), `GatewayHost.OnSnapshot` (InitGateway only; runs after each snapshot while the module is enforced, must not block; an error makes the module unavailable on that gateway), `GatewayHost.Call` (a server handler of `Host.HandleGatewayCall`, at most 1 MiB, fails while the tunnel is down), `GatewayHost.Report` (like `Call` without an answer, spooled on disk and retried), `GatewayHost.Resource` and `GatewayHost.Credential` (from the snapshot and the server's module route), `GatewayHost.Owner` (one online instance owns a key), `GatewayHost.DialSSH` (pinned host key or host certificate, never trust on first use; `host key not pinned`) and `GatewayHost.DialTarget` (dials like a session). A handler of `Host.HandleGatewayCall` gets the `GatewayCaller` (`OrgID`, `PoolID`, `InstanceID` from the client certificate) and must scope its data to them.

## Extension points

Each extension point is called from one place in the core; without a registered hook the core makes no call. A hook is called only while its feature is enforced, for most of them in the organization of the work ([Organizations](#organizations-grants-plans-limits)), after the hooks of modules with a lower `Name`.

| Add with | Called | Error or panic |
| --- | --- | --- |
| `Host.AddAuthConnector` (Init) | browser and password logins, `idp.recheck` of kind `Kind()`; kinds `^[a-z][a-z0-9_]{0,31}$`, `oidc` and `password` reserved | login refused |
| `Host.AddApprovalRule` (Init) | creation, votes and eligibility of approvals whose policy names the rule; names `^[a-z][a-z0-9_]{0,31}$`, `core` reserved | approval refused (`approval rule unavailable` without the grant) |
| `Host.AddApprovalHook` (Init) | in the creation tx of every approval while the module is granted | a `*connect.Error` with `InvalidArgument`, `FailedPrecondition` or `Unavailable` reaches the client; else `approval hook failed`. A transaction that the hook opens with `Host.InOrg`, `Host.InOrgReadOnly` or `Host.System` and its own `ctx` is committed on its own and has a connection of a small pool: one at a time for each organization, and with `Host.System` one at a time for all organizations together; after 5 s an error that the hook returns as it is. Do not open a second one of the same kind inside the first: it waits for the first |
| `Host.AddApprovalChannel` (Init) | `Host.NotifyChannels` and approval changes; kinds `^[a-z]{1,16}$`, `ViaUI` and `ViaOnCall` reserved | logged, retried by the job |
| `Host.AddAuditSink` (Init) | export of every sink of the `AuditSinkKind` | batch retried; `audit.RetryAfterError` sets the wait |
| `Host.AddSnapshotPart` (Init) | snapshot build of every pool | part left out, module unavailable on the pool |
| `Host.HandleGatewayCall` (Init) | `GatewayHost.Call` and `GatewayHost.Report` of `<Name>.<method>` | `Internal` `module call failed` |
| `Host.AddSessionRequirement` (Init) | every session and module credential read of a resource | session refused |
| `GatewayHost.AddCredentialIssuer` (InitGateway) | once per session of its `Types` after the server started it | session refused |
| `GatewayHost.AddSessionGate` (InitGateway) | once per session before it starts | session refused or ended |
| `GatewayHost.AddOutputFilter` (InitGateway) | once per session; its filter on every output stream | session refused |
| `Host.AddTextMasker` (Init) | every text the server sends to an LLM | nothing sent |
| `Host.AddKeyStore` (Init) | CA and OAuth key creation and signing; kinds `^[a-z][a-z0-9_]{0,31}$`; keys are made only while the feature is configurable, signed once and checked before use; `KeySignTimeout` per sign, signatures never cached | key not used |
| `Host.AddRecordingLock` (Init) | `OnFinish` of every finished recording while enforced; `Held` and `HoldWindows` always | data kept |
| `Host.AddPolicyContext` (Init) | once per new approval, outside any tx, within `PolicyContextTimeout` | its attributes dropped |
| `Host.AddOrgPlans` (Init) | the first time the plan of an organization is needed, again after `werbot_org_plan_changed`, a license change or a reconnect, and in every call of `Limits.AuditRetention`; one source, asked with or without the module's grant, at most 2 s | the last known plan, else the license without configuration; `Limits.AuditRetention` is an error |
| `Host.AddSessionHook` (Init) | once per closed session, in a savepoint of the closing tx | its writes rolled back |
| `Host.OnOrgPurge` (Init) | before anything of a deleted organization is deleted for good, 30 s for a call, whatever the license and the plan grant; again after an error, and it can come again after it worked, so it must be idempotent; `left` is what the module leaves elsewhere, also with an error: at most 64 KiB of JSON, nested at most 32 deep and without NUL characters, which `organization.purged` keeps for good, so no secrets and no personal data, and ids and large numbers as strings; a call that does not return in time has failed and goes on beside the next one | the purge waits and calls it again, mostly within the hour, later when something else such as a legal hold stops the purge; when the module has only failed for seven days, the purge goes on without it, so an error protects no data; the seven days start again when something else stops the purge for more than two days: to forbid a deletion, answer with `HoldWindows` of a hook of `Host.AddRecordingLock`, which has no such limit; the text of the error goes to the log of the server, so no secret in it |
| `secrets.Register` (package `init`) | every reference of the provider's kind | session refused |

`Begin`, `Finish` and `Password` of an auth connector get no principal, also not in the context of their request: a sign-in does not depend on who the browser is signed in as, so `Auth().Principal` answers unauthenticated there and `Host.OpenOrg` opens for the organization of the identity provider.

## Hot path rules

- Gateway hooks (`GatewayHost.AddCredentialIssuer`, `GatewayHost.AddSessionGate`, `GatewayHost.AddOutputFilter`) run in the pipeline input → view → connector once per session or output stream; with no hook there is no call.
- A hook error on the data path ends the session (fail closed); it never skips the hook.
- The latency budgets of the hot path hold with modules enabled: `make bench-hot` checks them.
- `SessionFilter.Stream` writes as it reads; it holds back only the tail that can still start a match and writes it on `Close`.

## Contract types

- Auth and identity: `Principal`, `IdPRef`, `ExternalIdentity`, `ClaimMapping`, `ExternalLink`, `IdPInfo`, `RecheckResult`, `LoginResult`, `ProvisionInput`, reasons `ReasonSCIM`, `ReasonSSF`, `ReasonIdP`, `ReasonInactive`; errors `ErrNotSupported`, `ErrInvalidCredentials`, `ErrNotFound`, `ErrAlreadyExists`, `ErrInvalidArgument`, `ErrLastOwner`, `ErrNoOwnerSignIn`, `ErrOrgInactive`, `ErrDomainNotVerified`.
- Approvals: `Approval` (with `Ticket`, `Title`, `Reason`, `URL`, `PolicyIDs`, `GrantsUntil`, `Classes`, `BreakGlass`, `ResourceLabels`, `RecentDenials`, `Risk`), `Vote`, `Evaluation`, `Subjects`, `ValidRuleName`, votes `VoteApprove`, `VoteDeny`, vias `ViaUI`, `ViaOnCall`, states `ApprovalPending`, `ApprovalApproved`, `ApprovalDenied`, `ApprovalExpired`, errors `ErrNotEligible`, `ErrNotPending`. In `ApprovalHook.OnCreate` of an access request `PolicyIDs` lists every matching policy, in `Approvals.Get` the approval's policy; `Title` is set for access requests only. A channel vote counts only where every manual policy of the approval allows chat approval (`chat_approve`), else `ErrNotEligible`. `Approvals.RevokeGrants` ends the live grants of an approval as the system (audit `access.grant.revoke`; a source matches `^[a-z]{1,16}$`) and returns how many it ended. A channel that gathers its messages calls `Approvals.Summarize` instead of posting an approval: the core sends the approver, or the shared chat, one `NotifyRequestsWaiting` with the number of approvals that wait.
- Channels: `Notification` with kinds `NotifyApproval`, `NotifyBreakGlass`, `NotifyAgentDangerous`, `NotifyDenial`, `NotifyModeration`, `NotifySupportAccess`, `NotifyRequestsWaiting`; never put a secret in one.
- Access management ([enterprise.md](enterprise.md#access-management-services)): `AccessScope`, `AccessItem`, `ResourceSelector`, kinds `ItemBinding`, `ItemTeamMember`, `ItemGrant`, `ItemAgentSponsorship`; `PolicyDraft` with `PolicyDraftCustom`, `PolicyDraftCommandRule`, `PolicyDraftMFARule`, `PolicyDraftResourceRules`, `PolicyDraftBinding`; `AccessRequest` with `OpConnect`, `OpExec`, `OpQuery`; `Decision`, `RecordedDecision`, `Outcome`, `Simulation`, `SimulationChange` with `BecameAllowed`, `BecameDenied`, `ObligationsChanged`; `CustomPolicyInput`.
- AI assistant ([enterprise.md](enterprise.md#ai-assistant-services)): `LLMMessage`, `LLMReply`, `ErrLLMNotConfigured`, `ErrLLMUnavailable`, `SessionInfo`, `SessionEvent`, `AuditFilter`, `AuditRecord`, `PolicyContextTimeout`.
- Gateway services: `MaxSnapshotPart` (4 MiB), `RequirementQuery`, `Requirement`, `CredentialInfo`, `ErrCredentialChanged`, `ErrInvalidCredential`, `TextMasker`, `KeySignTimeout` (5 s), `AuditSinkKind` (`Timeout` at most 5m30s, 0 means 15 s; `MaxBatch` 0 means 500; `MaxBatchBytes` 0 means 1 MiB; formats among `ocsf`, `native`, `cef`, `leef`).
- Plans, limits and usage of an organization: `Plan` (`Name`, `Features`, `Limits` with no key meaning no limit, `State`), states `PlanState`: `PlanActive`, `PlanPastDue`, `PlanFrozen` (settings cannot change), `PlanFree`; limit keys `Limit`: `LimitActiveHumans`, `LimitActiveAgents`, `LimitGatewayPools`, `LimitAuditRetentionDays`, `LimitRecordingRetentionDays`, `LimitRelayConnections`, `LimitOwnStorage`, `LimitAPIRate`, `LimitStatementTimeoutMS`, `LimitChildOrganizations`; `UsageCounts` (active people and agents) and `ErrLimitReached`. `OrgInfo` is a child organization: `ID`, `Name`, `State` (`active`, `suspended`, `blocked`, `pending_deletion` or `purging`), `CreatedAt`, `Limits` (its quotas), `Owned` (an owner accepted the invitation) and `MSPAccess` (`approval` or `standing`).
- `sdk/gateway`: `gateway.Secret` (`LogValue` redacts it), `gateway.Resource`, `gateway.User`, `gateway.Session` with kinds `gateway.KindTerminal`, `gateway.KindExec`, `gateway.KindStream`, `gateway.KindDatagram`, `gateway.KindHTTP`; `gateway.GateEvent` with `gateway.GateJoined`, `gateway.GateLeft`, `gateway.GatePause`, `gateway.GateResume`, `gateway.GateTerminate`; `gateway.ClientTLS` (the database TLS settings of the connectors).
- `sdk/secrets`: `secrets.Store`, `secrets.Ref` (`Scheme`, `VersionID`, `Pinned`), `secrets.ParseRef`, `secrets.Register`, `secrets.Lookup`, `secrets.LookupScheme`, `secrets.Kinds`, `secrets.Material` with `secrets.MaterialJWT`, `secrets.MaterialSecret`, `secrets.MaterialSAToken`, `secrets.MaterialCert`, `secrets.RetryHint`, `secrets.Result`, `secrets.ErrUnavailable`, `secrets.ErrNotFound`, `secrets.FetchTimeout`, `secrets.RefetchTimeout`, checks `secrets.ValidStoreName`, `secrets.ValidMount`, `secrets.ValidNamespace`, `secrets.ValidAddress`. A reference of a scheme other than `vault://` parses only when a `secrets.Describer` registered it; `secrets.Register` panics on an empty or taken scheme.
- `sdk/audit`: `audit.Record`, `audit.SinkConfig` (with `Format`), `audit.RetryAfterError` (text `sink asked to retry after <d>`), `audit.SyslogConfig`, `audit.SendSyslog`, `audit.HTTPClient`. Both senders apply the sink network policy: no proxy, no unspecified, link-local or multicast address after DNS, TLS 1.2+, redirects as responses, no keep-alive.
- `sdk/recordings`: `recordings.Object`, `recordings.Recording`, `recordings.Filter`, `recordings.Window` (a zero `From` or `To` is open), `recordings.LockConfig`, `recordings.ModeGovernance`, `recordings.ModeCompliance`, `recordings.ErrLockUnsupported`, `recordings.ErrNotSent`, `recordings.ErrSentOnce`.

## Implemented by Werbot

Only the core implements these 24 interfaces. Each has an unexported method of its package, so no other package can implement it, and a minor release may add methods to it. Werbot's implementations and fakes embed the package's marker (`Implemented`); a module only calls them.

| Interface | Methods |
| --- | --- |
| `Host` | `DB`, `InOrg`, `InOrgReadOnly`, `System`, `WithOrg`, `Handle`, `Entitled`, `Subscribe`, `Held`, `License`, `Grant`, `AddOrgPlans`, `Usage`, `Limits`, `OnLicenseChange`, `Jobs`, `Leader`, `Auth`, `Audit`, `Seal`, `Open`, `SealOrg`, `OpenOrg`, `Mail`, `Notify`, `NotifyChannels`, `Allow`, `Logger`, `Metrics`, `AddAuthConnector`, `AddApprovalRule`, `AddApprovalHook`, `AddApprovalChannel`, `AddAuditSink`, `Identity`, `Orgs`, `Approvals`, `WebURL`, `SafeHTTP`, `IssueWorkloadJWT`, `AddSnapshotPart`, `SnapshotChanged`, `AddSessionRequirement`, `Credentials`, `HandleGatewayCall`, `AddTextMasker`, `AddKeyStore`, `KeyStoreInUse`, `AddRecordingLock`, `Recordings`, `Access`, `Policy`, `AuditRetention`, `LLM`, `AddSessionHook`, `Sessions`, `SearchAudit`, `AddPolicyContext`, `OnOrgPurge` |
| `GatewayHost` | `License`, `Logger`, `Metrics`, `SnapshotPart`, `OnSnapshot`, `Call`, `Report`, `AddCredentialIssuer`, `AddSessionGate`, `AddOutputFilter`, `Resource`, `Credential`, `Owner`, `DialSSH`, `DialTarget` |
| `Auth` | `Principal`, `RequireRole`, `RequireFreshMFA`, `RequireInstanceAdmin`, `StillInstanceAdmin`, `ClientIP` |
| `Identity` | `ExternalLogin`, `ChangingMembers`, `ChangingGroups`, `CloseAccess`, `Deprovision`, `Reactivate`, `RevokeSessions`, `Provision`, `WithdrawProvider`, `QueueRoles`, `ApplyRoleMapping`, `ApplyRoleMappings`, `CreateTeam`, `RenameTeam`, `DeleteTeam`, `SetTeamMember`, `SetTeamMembers`, `UserByVerifiedEmail`, `CreateUser`, `AllowLetter`, `CreateOrganization`, `KeepsOwnerSignIn`, `LearnOwnerPlans`, `MailOwners` |
| `Approvals` | `Decide` (refuses `ui` and `oncall`), `AddVote` (refuses `ui`), `Get`, `AddApprovers`, `ResolveSubjects`, `SetPolicyRule`, `RevokeGrants`, `View`, `Summarize` |
| `Access` | `Items`, `Revoke` |
| `Policy` | `Evaluate`, `Simulate`, `Schema`, `Validate`, `CreateCustom` |
| `Sessions` | `Get`, `Events` |
| `LLM` | `Configured`, `Chat`, `Mask`, `ApprovalText` |
| `Credentials` | `Info`, `Replace` |
| `Usage` | `Active` |
| `Limits` | `Check`, `AuditRetention` |
| `Orgs` | `Create`, `Children`, `InviteOwner`, `SetLimit`, `Enter` |
| `Jobs` | `AddWorker`, `AddCleanupWorker`, `Periodic`, `Insert` |
| `Leader` | `Run` |
| `Metrics` | `Counter`, `Gauge`, `Histogram` |
| `Counter` | `Inc`, `Add` |
| `Gauge` | `Set`, `Add` |
| `Histogram` | `Observe` |
| `gateway.GateControl` | `Wait`, `Start`, `Pause`, `Resume`, `Terminate`, `CanWait`, `Events` |
| `recordings.Store` | `Kind`, `LockConfig`, `LockConfigOf`, `Retain`, `LegalHold`, `LegalHoldOf`, `Find` |
| `secrets.Auth` | `Login` |
| `secrets.WorkloadIdentity` | `JWT`, `Certificate` (optional part of the gateway's auth, type-asserted) |
| `secrets.Dialer` | `DialContext` (optional part of the gateway's auth, type-asserted) |

## Implemented by modules

Modules implement these 21 interfaces; their method sets are frozen in v1.

| Interface | Methods |
| --- | --- |
| `AuthConnector` | `Kind`, `Feature`, `List`, `Begin`, `Finish`, `Password`, `Recheck`, `StaleLinks` |
| `ProviderLister` | `ListProviders` (optional part of an `AuthConnector`, type-asserted) |
| `LinkReleaser` | `ReleaseLink` (optional part of an `AuthConnector`, type-asserted) |
| `ApprovalRule` | `Name`, `Feature`, `Snapshot`, `Evaluate`, `Eligible` |
| `ApprovalHook` | `OnCreate` |
| `ApprovalChannel` | `Kind`, `Feature`, `Notify` |
| `SnapshotPart` | `Name`, `Build` |
| `PolicyContext` | `Name`, `Feature`, `Approval` |
| `OrgPlans` | `Plan` |
| `SessionHook` | `Feature`, `OnEnd` |
| `SessionRequirement` | `Feature`, `Require` |
| `CredentialIssuer` | `Feature`, `Types`, `Applies`, `Issue` |
| `SessionGate` | `Feature`, `Applies`, `Admit` |
| `OutputFilter` | `Feature`, `Session` |
| `SessionFilter` | `Stream`, `Cell`, `JSON` |
| `KeyStore` | `Kind`, `Feature`, `Create`, `Signer` |
| `recordings.LockHook` | `OnFinish`, `Held`, `HoldWindows` |
| `secrets.Provider` | `Kind`, `Fetch` |
| `secrets.Describer` | `Scheme`, `Feature`, `AuthMethods`, `ValidateStore`, `ValidateRef` |
| `secrets.Retryable` | `Refetch` |
| `secrets.BatchFetcher` | `FetchBatch` |

## Compatibility

- Within v1 the packages only grow: no exported name is removed or renamed, and no signature or meaning changes.
- A minor release may add methods to the interfaces in [Implemented by Werbot](#implemented-by-werbot).
- The interfaces in [Implemented by modules](#implemented-by-modules) never change. New behaviour comes as a separate optional interface that the core type-asserts, like `secrets.Retryable` and `secrets.BatchFetcher`.
- Deprecated names (`Module.Feature`, `Host.Entitled`) keep working; removal needs a new major version of the core module.
- `make sdk-apidiff` checks this with `apidiff -incompatible` against the newest `v1.*` tag whose `docs/sdk.md` says `Status: v1 (frozen)`; CI runs it on every pull request.
- A Werbot Enterprise `vX.Y.*` release is built on the core `vX.Y.*` release.

## Testing modules

- `github.com/werbot/werbot/pkg/werbot/werbottest` starts a real server on a test database with a test license (`Start`, `Options`, `Server.SetLicense`, `Server.DeleteLicense`, `Server.RunJob`, `ServeConnector`); only tests import it. The server runs as `werbot_app`; `Server.Pool` runs as `werbot_system`, so test SQL sees every organization. `Server.NewOrg` adds a `Tenant` (an organization with one object of every core kind), `Server.NewChildOrg` one with a parent organization, `Server.ClientAs` signs in as one of its users, `Server.BearerAs` makes a CLI or agent token; `ExportColumns` lists what the data export of an organization does with every column, and `ExportRows` returns the rows it writes; `InOrg`, `InOrgReadOnly` and `System` stand in for `Host.InOrg`, `Host.InOrgReadOnly` and `Host.System` in fakes.
- `github.com/werbot/werbot/sdk/sdktest` has `NewGatewayHost` (a fake `GatewayHost` that records reports, gates and filters) and `NewGateControl` (a fake `gateway.GateControl`).
- A test fake of an interface in [Implemented by Werbot](#implemented-by-werbot) embeds the interface itself, left nil, or the marker of its package (`sdk.Implemented`, `gateway.Implemented`, `recordings.Implemented` or `secrets.Implemented`). With the interface, a method that the fake does not have panics when it is called; with the marker, the fake stops compiling when a minor release adds a method.
- `werbottest` and `sdktest` are outside the freeze: they may change in a minor release.
