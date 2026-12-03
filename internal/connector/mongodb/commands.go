package mongodb

import (
	"strings"

	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// nsKind is where a command takes its namespace from.
type nsKind uint8

const (
	nsNone nsKind = iota // no namespace, or one the command's rules read
	nsColl               // the value of the first key: a collection of $db
	nsDB                 // $db itself
)

// command is the classification of one command name; more reads its other
// fields (filters, pipelines, foreign namespaces).
type command struct {
	class shellclass.Class
	ns    nsKind
	more  func(*classification, bsoncore.Document)
}

var (
	readOnly    = command{class: shellclass.Read}
	readColl    = command{class: shellclass.Read, ns: nsColl}
	readDB      = command{class: shellclass.Read, ns: nsDB}
	writeColl   = command{class: shellclass.Write, ns: nsColl}
	destroyColl = command{class: shellclass.Destructive, ns: nsColl}
	privileged  = command{class: shellclass.Privilege}
)

var commands = map[string]command{
	"find": readColl, "count": readColl, "distinct": readColl, "killCursors": readColl, "listIndexes": readColl,
	"listSearchIndexes": readColl, "collStats": readColl, "listCollections": readDB, "dbStats": readDB,
	"aggregate":     {class: shellclass.Read, more: aggregate},
	"getMore":       {class: shellclass.Read, more: getMore},
	"listDatabases": readOnly, "ping": readOnly, "hello": readOnly, "isMaster": readOnly, "ismaster": readOnly, "buildInfo": readOnly,
	"getParameter": readOnly, "getCmdLineOpts": readOnly, "getLog": readOnly, "connectionStatus": readOnly, "hostInfo": readOnly,
	"serverStatus": readOnly, "whatsmyuri": readOnly, "atlasVersion": readOnly, "startSession": readOnly, "endSessions": readOnly,
	"refreshSessions": readOnly, "commitTransaction": readOnly, "abortTransaction": readOnly,

	"insert": writeColl, "createIndexes": writeColl, "createSearchIndexes": writeColl, "updateSearchIndex": writeColl,
	"convertToCapped":  writeColl,
	"update":           {class: shellclass.Write, ns: nsColl, more: statements("updates")},
	"delete":           {class: shellclass.Write, ns: nsColl, more: statements("deletes")},
	"findAndModify":    {class: shellclass.Write, ns: nsColl, more: func(c *classification, d bsoncore.Document) { c.filter(d, "query") }},
	"create":           {class: shellclass.Write, ns: nsColl, more: view},
	"collMod":          {class: shellclass.Write, ns: nsColl, more: view},
	"renameCollection": {class: shellclass.Write, more: rename},
	"bulkWrite":        {class: shellclass.Write, more: bulkWrite},

	"drop": destroyColl, "dropIndexes": destroyColl, "dropSearchIndex": destroyColl,
	"dropDatabase": {class: shellclass.Destructive, ns: nsDB},

	"createUser": privileged, "updateUser": privileged, "dropUser": privileged, "dropAllUsersFromDatabase": privileged,
	"grantRolesToUser": privileged, "revokeRolesFromUser": privileged, "usersInfo": privileged, "createRole": privileged,
	"updateRole": privileged, "dropRole": privileged, "dropAllRolesFromDatabase": privileged,
	"grantPrivilegesToRole": privileged, "revokePrivilegesFromRole": privileged, "grantRolesToRole": privileged,
	"revokeRolesFromRole": privileged, "rolesInfo": privileged, "setParameter": privileged, "shutdown": privileged,
	"currentOp": privileged, "killOp": privileged, "killSessions": privileged, "killAllSessions": privileged,
	"killAllSessionsByPattern": privileged, "fsync": privileged, "fsyncUnlock": privileged, "logout": privileged,
	"setFeatureCompatibilityVersion": privileged, "setDefaultRWConcern": privileged, "logRotate": privileged,
	"rotateCertificates": privileged, "saslStart": privileged, "saslContinue": privileged, "authenticate": privileged,
}

// lookupCommand finds name in the table; every replSet* command is privilege.
func lookupCommand(name string) (command, bool) {
	if cmd, ok := commands[name]; ok {
		return cmd, true
	}
	if strings.HasPrefix(name, "replSet") {
		return privileged, true
	}
	return command{}, false
}

// Known reports whether the classifier knows command, so the tables of its
// result are complete. Callers that check every namespace (allowed_databases)
// refuse an unknown command.
func Known(command string) bool {
	_, ok := lookupCommand(command)
	return ok || command == "explain"
}

// command classifies the command doc by its first key; false for an unknown
// command. An explain is classified as the command it explains, with the
// outer $db; an explain inside an explain is unknown.
func (c *classification) command(doc bsoncore.Document, explained bool) bool {
	first, err := doc.IndexErr(0)
	if err != nil {
		return false
	}
	name := first.Key()
	if name == "explain" {
		return !explained && c.explain(first.Value())
	}
	cmd, ok := lookupCommand(name)
	if !ok {
		return false
	}
	c.add(cmd.class)
	written := cmd.class == shellclass.Write || cmd.class == shellclass.Destructive
	switch cmd.ns {
	case nsColl:
		c.collection(first.Value(), written)
	case nsDB:
		c.database(written)
	}
	if cmd.more != nil {
		cmd.more(c, doc)
	}
	return true
}

// explain classifies the explained command v; an inner $db other than the
// outer one is opaque.
func (c *classification) explain(v bsoncore.Value) bool {
	inner, ok := v.DocumentOK()
	if !ok {
		return false
	}
	if db := field(inner, "$db"); db.Type != 0 && stringField(inner, "$db") != c.db {
		c.opaque()
	}
	return c.command(inner, true)
}

// filter adds destructive when the filter key of d is missing or empty.
func (c *classification) filter(d bsoncore.Document, key string) {
	v := field(d, key)
	if v.Type == 0 {
		c.add(shellclass.Destructive)
		return
	}
	f, ok := v.DocumentOK()
	switch {
	case !ok:
		c.opaque()
	case len(f) <= 5:
		c.add(shellclass.Destructive)
	}
}

// statements checks the q filter of each update or delete statement.
func statements(key string) func(*classification, bsoncore.Document) {
	return func(c *classification, d bsoncore.Document) {
		c.documents(field(d, key), func(s bsoncore.Document) { c.filter(s, "q") })
	}
}

// aggregate reads the target (a collection, or 1 for the database) and the
// pipeline.
func aggregate(c *classification, d bsoncore.Document) {
	v := field(d, "aggregate")
	if f, ok := v.AsFloat64OK(); ok && f == 1 {
		c.dbLevel = true
		c.database(false)
	} else {
		c.collection(v, false)
	}
	c.pipeline(field(d, "pipeline"))
}

func getMore(c *classification, d bsoncore.Document) { c.collection(field(d, "collection"), false) }

// view reads the source collection and pipeline of a view (create, collMod).
func view(c *classification, d bsoncore.Document) {
	if v := field(d, "viewOn"); v.Type != 0 {
		c.collection(v, false)
	}
	c.pipeline(field(d, "pipeline"))
}

// rename reads the full source and target namespaces, both written (the
// source is removed); dropTarget is destructive.
func rename(c *classification, d bsoncore.Document) {
	c.fullNamespace(field(d, "renameCollection"), true)
	c.fullNamespace(field(d, "to"), true)
	if truthy(field(d, "dropTarget")) {
		c.add(shellclass.Destructive)
	}
}

// bulkWrite reads every operation (an update or delete with an empty filter
// is destructive) and the namespaces of nsInfo, all of them written.
func bulkWrite(c *classification, d bsoncore.Document) {
	c.documents(field(d, "ops"), func(op bsoncore.Document) {
		first, err := op.IndexErr(0)
		switch {
		case err != nil:
			c.opaque()
		case first.Key() == "update" || first.Key() == "delete":
			c.filter(op, "filter")
		case first.Key() != "insert":
			c.opaque()
		}
	})
	n := 0
	c.documents(field(d, "nsInfo"), func(ns bsoncore.Document) {
		n++
		c.fullNamespace(field(ns, "ns"), true)
	})
	if n == 0 {
		c.opaque()
	}
}

// truthy is how the server reads a boolean option: missing, null, false and
// 0 are false; any other value is true.
func truthy(v bsoncore.Value) bool {
	switch v.Type {
	case 0, bsoncore.TypeNull:
		return false
	case bsoncore.TypeBoolean:
		return v.Boolean()
	}
	if f, ok := v.AsFloat64OK(); ok {
		return f != 0
	}
	return true
}
