package mongoconnector

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// statusReply answers connectionStatus with roles ([role, db] pairs); any
// other command gets {ok: 1}.
func statusReply(roles ...[2]string) func(bson.Raw) bson.Raw {
	return func(cmd bson.Raw) bson.Raw {
		if _, err := cmd.LookupErr("connectionStatus"); err != nil {
			return mustDoc(bson.D{{Key: "ok", Value: 1.0}})
		}
		arr := bson.A{}
		for _, r := range roles {
			arr = append(arr, bson.D{{Key: "role", Value: r[0]}, {Key: "db", Value: r[1]}})
		}
		return mustDoc(bson.D{{Key: "authInfo", Value: bson.D{
			{Key: "authenticatedUsers", Value: bson.A{bson.D{{Key: "user", Value: "agent"}, {Key: "db", Value: "admin"}}}},
			{Key: "authenticatedUserRoles", Value: arr},
		}}, {Key: "ok", Value: 1.0}})
	}
}

func mustDoc(d bson.D) bson.Raw {
	raw, err := bson.Marshal(d)
	if err != nil {
		panic(err)
	}
	return raw
}

func checkMongo(t *testing.T, db *mongotest.DB, agent gateway.Secret) (status, detail string) {
	t.Helper()
	raw, err := protojson.Marshal(configOf(t, db))
	if err != nil {
		t.Fatal(err)
	}
	r := gateway.Resource{Name: "docs", Type: "mongodb", Config: raw}
	status, detail = Connector{}.CheckReadonly(t.Context(), r, passwordSecret("primary-unused"), agent, tcpDial)
	if strings.Contains(detail, marker) {
		t.Fatal("a readonly detail carries the agent credential")
	}
	return status, detail
}

// agentStatusOnly fails unless db got exactly one connectionStatus with
// showPrivileges, as agent.
func agentStatusOnly(t *testing.T, db *mongotest.DB) {
	t.Helper()
	msgs := db.Msgs()
	if len(msgs) != 1 {
		t.Fatalf("commands %v, want one connectionStatus", db.Commands())
	}
	if show, _ := msgs[0].Body.Lookup("showPrivileges").BooleanOK(); msgs[0].User != "agent" || !show {
		t.Fatal("connectionStatus must ask for privileges as agent")
	}
}

// The agent logs in as agent_username and reads connectionStatus: roles
// built-in read (any database) and readAnyDatabase (admin only) are ok, any
// other role, readAnyDatabase of another database included, is has_write; no
// role is error.
func TestMongoReadonlyCheck(t *testing.T) {
	cases := []struct {
		roles          [][2]string
		status, detail string
	}{
		{[][2]string{{"read", "app"}}, gateway.ReadonlyOK, ""},
		{[][2]string{{"readAnyDatabase", "admin"}, {"read", "logs"}}, gateway.ReadonlyOK, ""},
		{[][2]string{{"readWrite", "app"}}, gateway.ReadonlyHasWrite, "role readWrite@app is not read-only"},
		{[][2]string{{"read", "app"}, {"dbAdmin", "app"}, {"myRead", "admin"}}, gateway.ReadonlyHasWrite,
			"role dbAdmin@app is not read-only; role myRead@admin is not read-only"},
		{[][2]string{{"readAnyDatabase", "app"}}, gateway.ReadonlyHasWrite, "role readAnyDatabase@app is not read-only"},
		{[][2]string{{"read", "$external"}}, gateway.ReadonlyHasWrite, "role read@$external is not read-only"},
		{nil, gateway.ReadonlyError, "no authenticated user"},
	}
	for _, c := range cases {
		db := startDB(t, mongotest.Options{Reply: statusReply(c.roles...)})
		status, detail := checkMongo(t, db, passwordSecret(marker))
		if status != c.status || detail != c.detail {
			t.Errorf("%v: got %s %q, want %s %q", c.roles, status, detail, c.status, c.detail)
		}
		agentStatusOnly(t, db)
	}
}

// A refused login, a failed command and an unrecognized reply are error.
func TestMongoReadonlyCheckErrors(t *testing.T) {
	db := startDB(t, mongotest.Options{Reply: statusReply([2]string{"read", "app"})})
	if status, _ := checkMongo(t, db, passwordSecret("wrong-password")); status != gateway.ReadonlyError {
		t.Fatalf("a refused login: got %s", status)
	}
	unrecognized := "mongodb: unrecognized connectionStatus reply"
	for name, c := range map[string]struct {
		reply  bson.D
		detail string
	}{
		"no authInfo":     {bson.D{{Key: "ok", Value: 1.0}}, unrecognized},
		"role not a doc":  {bson.D{{Key: "authInfo", Value: bson.D{{Key: "authenticatedUserRoles", Value: bson.A{"readWrite"}}}}, {Key: "ok", Value: 1.0}}, unrecognized},
		"role without db": {bson.D{{Key: "authInfo", Value: bson.D{{Key: "authenticatedUserRoles", Value: bson.A{bson.D{{Key: "role", Value: "read"}}}}}}, {Key: "ok", Value: 1.0}}, unrecognized},
		"failed command":  {bson.D{{Key: "ok", Value: 0.0}, {Key: "errmsg", Value: "not authorized"}}, "not authorized"},
	} {
		db := startDB(t, mongotest.Options{Reply: func(bson.Raw) bson.Raw { return mustDoc(c.reply) }})
		if status, detail := checkMongo(t, db, passwordSecret(marker)); status != gateway.ReadonlyError || detail != c.detail {
			t.Errorf("%s: got %s %q", name, status, detail)
		}
	}
}
