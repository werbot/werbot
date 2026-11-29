package mongoconnector

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// helloLimits are the fields of the database's hello the client's hello
// repeats; nothing else of the topology reaches the client.
var helloLimits = []string{"maxBsonObjectSize", "maxMessageSizeBytes", "maxWriteBatchSize",
	"logicalSessionTimeoutMinutes", "minWireVersion", "maxWireVersion"}

// localHello is the gateway's answer to a client's hello: a standalone
// writable primary with the limits and wire versions of the database's
// hello up. It never carries hosts, setName, primary, me, compression,
// saslSupportedMechs, speculativeAuthenticate, topologyVersion or msg.
// legacy (isMaster) adds ismaster.
func localHello(up bson.Raw, legacy bool, connID int64, now time.Time) bson.Raw {
	start, d := bsoncore.AppendDocumentStart(nil)
	if legacy {
		d = bsoncore.AppendBooleanElement(d, "ismaster", true)
	}
	d = bsoncore.AppendBooleanElement(d, "isWritablePrimary", true)
	d = bsoncore.AppendBooleanElement(d, "helloOk", true)
	for _, k := range helloLimits {
		if v, err := up.LookupErr(k); err == nil {
			d = bsoncore.AppendValueElement(d, k, bsoncore.Value{Type: bsoncore.Type(v.Type), Data: v.Value})
		}
	}
	d = bsoncore.AppendDateTimeElement(d, "localTime", now.UnixMilli())
	d = bsoncore.AppendInt64Element(d, "connectionId", connID)
	d = bsoncore.AppendBooleanElement(d, "readOnly", false)
	d = bsoncore.AppendDoubleElement(d, "ok", 1)
	d, _ = bsoncore.AppendDocumentEnd(d, start)
	return d
}

// errorReply is the command error document {ok: 0, code, codeName, errmsg}.
func errorReply(code int32, codeName, errmsg string) bson.Raw {
	return bson.Raw(bsoncore.NewDocumentBuilder().AppendDouble("ok", 0).AppendInt32("code", code).
		AppendString("codeName", codeName).AppendString("errmsg", errmsg).Build())
}

// Gateway replies: a refused operation (13), a client login (18), a
// database the gateway could not reach or log in to (6).
func unauthorized(msg string) bson.Raw { return errorReply(13, "Unauthorized", msg) }

var saslRefused = errorReply(18, "AuthenticationFailed",
	"authentication is handled by werbot; remove credentials from the connection string")

func hostUnreachable(resource string) bson.Raw {
	return errorReply(6, "HostUnreachable", dbproxy.ConnectionFailed(resource))
}
