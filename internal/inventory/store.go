package inventory

import (
	"context"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/inventory/dbq"
)

// Store is the persistence the use cases need.
type Store interface {
	CreateResource(ctx context.Context, arg dbq.CreateResourceParams) (uuid.UUID, error)
	UpdateResource(ctx context.Context, arg dbq.UpdateResourceParams) (int64, error)
	DeleteResource(ctx context.Context, arg dbq.DeleteResourceParams) (int64, error)
	GetResource(ctx context.Context, arg dbq.GetResourceParams) (dbq.GetResourceRow, error)
	ListResources(ctx context.Context, arg dbq.ListResourcesParams) ([]dbq.ListResourcesRow, error)
	ResourceTypeOwnedBy(ctx context.Context, arg dbq.ResourceTypeOwnedByParams) (string, error)
	DeleteLabels(ctx context.Context, arg dbq.DeleteLabelsParams) error
	InsertLabels(ctx context.Context, arg dbq.InsertLabelsParams) error
	InsertHostKey(ctx context.Context, arg dbq.InsertHostKeyParams) (int64, error)
	GetHostKeyFingerprint(ctx context.Context, arg dbq.GetHostKeyFingerprintParams) (string, error)
	DeleteHostKey(ctx context.Context, arg dbq.DeleteHostKeyParams) (int64, error)
	NotifyHostKeyChanged(ctx context.Context, orgID uuid.UUID) error
	DeleteMCPUpstreamTokens(ctx context.Context, arg dbq.DeleteMCPUpstreamTokensParams) error

	LockReportedResource(ctx context.Context, arg dbq.LockReportedResourceParams) (string, error)
	ResourceToolPins(ctx context.Context, arg dbq.ResourceToolPinsParams) ([]dbq.ResourceToolPinsRow, error)
	InsertToolPin(ctx context.Context, arg dbq.InsertToolPinParams) error
	BlockChangedToolPin(ctx context.Context, arg dbq.BlockChangedToolPinParams) error
	ListToolPins(ctx context.Context, arg dbq.ListToolPinsParams) ([]dbq.McpToolPin, error)
	GetToolPinForUpdate(ctx context.Context, arg dbq.GetToolPinForUpdateParams) (dbq.McpToolPin, error)
	DecideToolPin(ctx context.Context, arg dbq.DecideToolPinParams) (dbq.McpToolPin, error)
	PoolToolPins(ctx context.Context, arg dbq.PoolToolPinsParams) ([]dbq.PoolToolPinsRow, error)
	ApprovedToolPins(ctx context.Context, orgID uuid.UUID) ([]dbq.McpToolPin, error)

	ListResourcePresets(ctx context.Context, orgID uuid.UUID) ([]dbq.ResourcePreset, error)
	GetResourcePreset(ctx context.Context, arg dbq.GetResourcePresetParams) (dbq.ResourcePreset, error)
	CreateResourcePreset(ctx context.Context, arg dbq.CreateResourcePresetParams) (dbq.ResourcePreset, error)
	UpdateResourcePreset(ctx context.Context, arg dbq.UpdateResourcePresetParams) (dbq.ResourcePreset, error)
	DeleteResourcePreset(ctx context.Context, arg dbq.DeleteResourcePresetParams) (int64, error)

	OrgGatewayIDs(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error)
	LockOrgPools(ctx context.Context, orgID uuid.UUID) error
	LockOrgPoolsShared(ctx context.Context, orgID uuid.UUID) error
	CreateGateway(ctx context.Context, arg dbq.CreateGatewayParams) (dbq.CreateGatewayRow, error)
	CreateGatewayIfAbsent(ctx context.Context, arg dbq.CreateGatewayIfAbsentParams) (uuid.UUID, error)
	GetGatewayIDByName(ctx context.Context, arg dbq.GetGatewayIDByNameParams) (uuid.UUID, error)
	AssignUnpooledResources(ctx context.Context, arg dbq.AssignUnpooledResourcesParams) (int64, error)
	ListGateways(ctx context.Context, orgID uuid.UUID) ([]dbq.ListGatewaysRow, error)
	UpdateGatewayAddresses(ctx context.Context, arg dbq.UpdateGatewayAddressesParams) (int64, error)
	DeleteGateway(ctx context.Context, arg dbq.DeleteGatewayParams) (int64, error)
	GetGatewayHostKey(ctx context.Context, arg dbq.GetGatewayHostKeyParams) (dbq.GetGatewayHostKeyRow, error)

	ListInstances(ctx context.Context, orgID uuid.UUID) ([]dbq.ListInstancesRow, error)
	AuthenticateInstance(ctx context.Context, arg dbq.AuthenticateInstanceParams) (dbq.AuthenticateInstanceRow, error)
	CreateInstance(ctx context.Context, arg dbq.CreateInstanceParams) error
	GetInstanceGatewayID(ctx context.Context, id uuid.UUID) (uuid.UUID, error)
	RenewInstanceCert(ctx context.Context, arg dbq.RenewInstanceCertParams) error
	HeartbeatInstance(ctx context.Context, arg dbq.HeartbeatInstanceParams) (int64, error)
	InstanceModules(ctx context.Context, arg dbq.InstanceModulesParams) ([]string, error)
	DeleteInstance(ctx context.Context, arg dbq.DeleteInstanceParams) (uuid.UUID, error)
	DeleteExpiredInstances(ctx context.Context) (int64, error)
	OnlineInstanceIDs(ctx context.Context, gatewayID uuid.UUID) ([]uuid.UUID, error)
	UpsertResourceHealth(ctx context.Context, arg dbq.UpsertResourceHealthParams) error
	SetAgentReadonlyChecked(ctx context.Context, arg dbq.SetAgentReadonlyCheckedParams) ([]dbq.SetAgentReadonlyCheckedRow, error)

	CreateJoinToken(ctx context.Context, arg dbq.CreateJoinTokenParams) (dbq.CreateJoinTokenRow, error)
	ListJoinTokens(ctx context.Context, arg dbq.ListJoinTokensParams) ([]dbq.ListJoinTokensRow, error)
	RevokeJoinToken(ctx context.Context, arg dbq.RevokeJoinTokenParams) (dbq.RevokeJoinTokenRow, error)
	SpendJoinToken(ctx context.Context, tokenHash []byte) (dbq.SpendJoinTokenRow, error)
	DeleteExpiredJoinTokens(ctx context.Context) (int64, error)

	CreateHostJoinToken(ctx context.Context, arg dbq.CreateHostJoinTokenParams) (dbq.CreateHostJoinTokenRow, error)
	ListHostJoinTokens(ctx context.Context, orgID uuid.UUID) ([]dbq.ListHostJoinTokensRow, error)
	RevokeHostJoinToken(ctx context.Context, arg dbq.RevokeHostJoinTokenParams) (bool, error)
	FindHostJoinToken(ctx context.Context, tokenHash []byte) (dbq.FindHostJoinTokenRow, error)
	LockHostJoinToken(ctx context.Context, tokenHash []byte) (dbq.LockHostJoinTokenRow, error)
	SpendHostJoinToken(ctx context.Context, arg dbq.SpendHostJoinTokenParams) error
	LockOrgHosts(ctx context.Context, orgID uuid.UUID) error
	FindSSHHostByKey(ctx context.Context, arg dbq.FindSSHHostByKeyParams) (dbq.FindSSHHostByKeyRow, error)
	LockSSHHostByKey(ctx context.Context, arg dbq.LockSSHHostByKeyParams) (dbq.LockSSHHostByKeyRow, error)
	SSHHostSerialTaken(ctx context.Context, arg dbq.SSHHostSerialTakenParams) (bool, error)
	HostPrincipalOwner(ctx context.Context, arg dbq.HostPrincipalOwnerParams) (dbq.HostPrincipalOwnerRow, error)
	InsertSSHHost(ctx context.Context, arg dbq.InsertSSHHostParams) (uuid.UUID, error)
	UpdateEnrolledSSHHost(ctx context.Context, arg dbq.UpdateEnrolledSSHHostParams) error
	SetSSHHostResource(ctx context.Context, arg dbq.SetSSHHostResourceParams) error

	GetSSHHostForRenew(ctx context.Context, id uuid.UUID) (dbq.GetSSHHostForRenewRow, error)
	LockSSHHostForRenew(ctx context.Context, arg dbq.LockSSHHostForRenewParams) (dbq.LockSSHHostForRenewRow, error)
	DeleteExpiredRenewNonces(ctx context.Context, hostID uuid.UUID) error
	InsertRenewNonce(ctx context.Context, arg dbq.InsertRenewNonceParams) error
	ConsumeRenewNonce(ctx context.Context, arg dbq.ConsumeRenewNonceParams) (int64, error)
	RenewSSHHost(ctx context.Context, arg dbq.RenewSSHHostParams) error
	RevokeSSHHost(ctx context.Context, arg dbq.RevokeSSHHostParams) (dbq.RevokeSSHHostRow, error)
	ListSSHHosts(ctx context.Context, orgID uuid.UUID) ([]dbq.ListSSHHostsRow, error)
	RevokedSSHHostSerials(ctx context.Context, orgID uuid.UUID) ([]int64, error)
	LockExpiringSSHHosts(ctx context.Context, windowSeconds float64) ([]dbq.LockExpiringSSHHostsRow, error)
	OrgManagerEmails(ctx context.Context, orgID uuid.UUID) ([]string, error)
	MarkSSHHostsNoticed(ctx context.Context, ids []uuid.UUID) error
	LockOrgCAs(ctx context.Context, orgID uuid.UUID) ([]dbq.LockOrgCAsRow, error)
}
