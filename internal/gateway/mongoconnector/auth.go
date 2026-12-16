package mongoconnector

import (
	"errors"
	"fmt"

	"github.com/xdg-go/scram"
	"github.com/xdg-go/stringprep"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
)

// saslSteps bounds the saslContinue round trips of one login.
const saslSteps = 4

// codeAuthFailed is the database's AuthenticationFailed: it refused the credential.
const codeAuthFailed = 18

var errServerSignature = errors.New("authentication failed: server signature")

// login authenticates up as user with sec: a client certificate as
// MONGODB-X509 on $external, a password as SCRAM-SHA-256 on auth_db; an
// empty secret logs nothing in (the database decides).
func (up *upstream) login(cfg *mongodbv1.Config, user string, sec gateway.Secret) error {
	switch {
	case len(sec.Value) == 0:
		return nil
	case connector.CredentialKind(sec.Kind) == connector.CredentialClientCert:
		_, err := up.command(bsoncore.NewDocumentBuilder().AppendInt32("authenticate", 1).
			AppendString("mechanism", "MONGODB-X509").AppendString("$db", "$external").Build())
		return authErr(err)
	}
	return up.scram(cfg.GetAuthDb(), user, string(sec.Value))
}

// scram runs a SCRAM-SHA-256 conversation in db; the server's signature
// must verify.
func (up *upstream) scram(db, user, password string) error {
	prepped, err := stringprep.SASLprep.Prepare(password) // the password only, as MongoDB drivers do
	var cl *scram.Client
	if err == nil {
		cl, err = scram.SHA256.NewClientUnprepped(user, prepped, "")
	}
	if err != nil {
		return errors.New("authentication failed: invalid username or password")
	}
	conv := cl.NewConversation()
	step, err := conv.Step("")
	if err != nil {
		return authErr(err)
	}
	reply, err := up.command(bsoncore.NewDocumentBuilder().AppendInt32("saslStart", 1).
		AppendString("mechanism", "SCRAM-SHA-256").AppendBinary("payload", 0, []byte(step)).AppendInt32("autoAuthorize", 1).
		AppendDocument("options", bsoncore.NewDocumentBuilder().AppendBoolean("skipEmptyExchange", true).Build()).
		AppendString("$db", db).Build())
	if err == nil {
		err = up.converse(db, conv, reply)
	}
	if err != nil {
		return authErr(err)
	}
	if !conv.Valid() {
		return errServerSignature
	}
	return nil
}

// converse answers the server's challenges from reply on until both sides
// are done, in at most saslSteps round trips.
func (up *upstream) converse(db string, conv *scram.ClientConversation, reply bson.Raw) error {
	for range saslSteps {
		done := truthy(reply, "done")
		if done && conv.Done() {
			return nil
		}
		step, err := conv.Step(string(payload(reply)))
		if err != nil || done && conv.Done() {
			return err
		}
		reply, err = up.command(bsoncore.NewDocumentBuilder().AppendInt32("saslContinue", 1).
			AppendInt32("conversationId", conversationID(reply)).AppendBinary("payload", 0, []byte(step)).
			AppendString("$db", db).Build())
		if err != nil {
			return err
		}
	}
	return errors.New("too many steps")
}

// payload is the SASL payload of a saslStart or saslContinue reply.
func payload(reply bson.Raw) []byte {
	_, b, _ := reply.Lookup("payload").BinaryOK()
	return b
}

func conversationID(reply bson.Raw) int32 {
	id, _ := reply.Lookup("conversationId").AsInt64OK()
	return int32(id) //nolint:gosec // the server's int32
}

// authErr is a failed login; one the database refused with
// AuthenticationFailed also matches gateway.ErrTargetAuth (the session may
// log in again with a refetched value).
func authErr(err error) error {
	if err == nil {
		return nil
	}
	var ce *commandError
	if errors.As(err, &ce) && ce.code == codeAuthFailed {
		return targetAuth{fmt.Errorf("authentication failed: %s", err)}
	}
	return errors.New("authentication failed: " + err.Error())
}

// targetAuth is a login error, its text unchanged, that matches
// gateway.ErrTargetAuth.
type targetAuth struct{ error }

func (targetAuth) Is(target error) bool { return target == gateway.ErrTargetAuth } //nolint:errorlint // a sentinel
