package mongoconnector

import (
	"context"
	"errors"
	"net"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
)

var (
	errNoUser      = errors.New("no authenticated user")
	errStatusReply = errors.New("mongodb: unrecognized connectionStatus reply")
)

// readRole reports a built-in read-only role: read exists in every database
// (a user-defined role cannot take a built-in name) except $external, where
// no role is built-in; readAnyDatabase is built-in only in admin, so the
// same name elsewhere is user-defined and may write.
func readRole(role, db string) bool {
	return role == "read" && db != "$external" || role == "readAnyDatabase" && db == "admin"
}

// connectionStatus is the check's command: the roles of the logged-in user.
var connectionStatus = bsoncore.NewDocumentBuilder().AppendInt32("connectionStatus", 1).
	AppendBoolean("showPrivileges", true).AppendString("$db", "admin").Build()

// CheckReadonly verifies that the agent_readonly credential of r can write
// nothing: it logs in through dial as agent_username with agent and reads
// connectionStatus {showPrivileges: true}; every role must be the built-in
// read or readAnyDatabase (readRole; custom roles are refused, R4). Findings are has_write
// with the first five; any failure, and no role at all, is error. primary
// is not used.
func (Connector) CheckReadonly(ctx context.Context, r gateway.Resource, _, agent gateway.Secret,
	dial func(ctx context.Context, network, address string) (net.Conn, error),
) (status, detail string) {
	findings, err := checkReadonly(ctx, r, agent, dial)
	return gateway.ReadonlyResult(findings, err, agent)
}

func checkReadonly(ctx context.Context, r gateway.Resource, agent gateway.Secret, dial dialer) ([]string, error) {
	cfg, err := resourceConfig(r)
	if err != nil {
		return nil, err
	}
	user := cfg.GetAgentUsername()
	if user == "" && connector.CredentialKind(agent.Kind) != connector.CredentialClientCert {
		return nil, errNoAgentUsername
	}
	up, err := dialUpstream(ctx, dial, cfg, user, agent)
	if err != nil {
		return nil, err
	}
	defer up.close()
	defer context.AfterFunc(ctx, up.close)()
	body, err := up.command(connectionStatus)
	if err != nil {
		return nil, err
	}
	return roleFindings(body)
}

// roleFindings is a finding per role of authInfo.authenticatedUserRoles
// other than readRole, as "role <role>@<db> is not read-only".
func roleFindings(body bson.Raw) ([]string, error) {
	arr, ok := body.Lookup("authInfo", "authenticatedUserRoles").ArrayOK()
	if !ok {
		return nil, errStatusReply
	}
	values, err := arr.Values()
	if err != nil {
		return nil, errStatusReply
	}
	if len(values) == 0 {
		return nil, errNoUser
	}
	var findings []string
	for _, v := range values {
		d, ok := v.DocumentOK()
		if !ok {
			return nil, errStatusReply
		}
		role, okRole := d.Lookup("role").StringValueOK()
		db, okDB := d.Lookup("db").StringValueOK()
		if !okRole || !okDB {
			return nil, errStatusReply
		}
		if !readRole(role, db) {
			findings = append(findings, "role "+role+"@"+db+" is not read-only")
		}
	}
	return findings, nil
}
