package dbquery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/connector/mongodb"
)

func init() { Register("mongodb", openMongo) }

var (
	errMongoDB    = errors.New(`mongodb: "$db" is required`)
	errMongoReply = errors.New("mongodb: the reply does not answer the command")
	errMongoNS    = errors.New("mongodb: the reply has an open cursor without a namespace")
)

// mongoConn is a warm MongoDB session through the gateway: OP_MSG commands
// without a login (the gateway logs in), each answered before the next.
type mongoConn struct {
	*stream
	id int32 // of the last request
}

func openMongo(_ context.Context, conn net.Conn) (Conn, error) {
	return &mongoConn{stream: newStream(conn)}, nil
}

// Query runs q.Text, one relaxed Extended JSON command with $db; a command
// that waits for an approval runs again until it passes or pendingAfter
// ends. Only the first batch of a cursor is read; an open cursor is killed.
func (c *mongoConn) Query(ctx context.Context, q Query) (Result, error) {
	cmd, err := mongoCommand(q.Text)
	if err != nil {
		return Result{}, sqlError{err}
	}
	limit := rowLimit(q.MaxRows)
	return pollApproval(ctx, func(ctx context.Context) (Result, error) {
		return c.exchange(ctx, func() (Result, error) { return c.run(cmd, limit) })
	})
}

// mongoCommand is the command of text, read as the gateway's classifier
// reads its text (mongodb.ParseText), with a string $db; the message must
// pass the gateway's frame rules.
func mongoCommand(text string) (bson.Raw, error) {
	cmd, err := mongodb.ParseText(text)
	if err != nil {
		return nil, err
	}
	if db, ok := cmd.Lookup("$db").StringValueOK(); !ok || db == "" {
		return nil, errMongoDB
	}
	if _, err := mongodb.ReadMessage(bytes.NewReader(mongodb.AppendMsg(nil, 0, 0, 0, cmd))); err != nil {
		return nil, err
	}
	return cmd, nil
}

// run sends cmd and reads its reply, up to limit documents of a cursor.
func (c *mongoConn) run(cmd bson.Raw, limit int) (Result, error) {
	reply, err := c.roundTrip(cmd)
	if err != nil {
		return Result{}, err
	}
	if ok, _ := reply.Lookup("ok").AsFloat64OK(); ok != 1 {
		return mongoError(reply)
	}
	batch, isCursor := reply.Lookup("cursor", "firstBatch").ArrayOK()
	if !isCursor {
		return Result{Status: StatusOK, Columns: []string{"result"}, Rows: [][]any{{extJSON(reply)}}, RowCount: 1}, nil
	}
	docs, err := batch.Values()
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: StatusOK, Columns: []string{"document"}, Rows: [][]any{}, Truncated: len(docs) > limit}
	for _, d := range docs[:min(len(docs), limit)] {
		text := d.String()
		if doc, ok := d.DocumentOK(); ok {
			text = extJSON(doc)
		}
		res.Rows = append(res.Rows, []any{text})
	}
	res.RowCount = len(res.Rows)
	if id, _ := reply.Lookup("cursor", "id").AsInt64OK(); id != 0 {
		res.Truncated = true
		err = c.killCursor(reply.Lookup("cursor", "ns"), id)
	}
	return res, err
}

// killCursor ends cursor id of namespace ns ("<db>.<collection>"); its
// reply is read and dropped. A cursor without a string ns is an error.
func (c *mongoConn) killCursor(ns bson.RawValue, id int64) error {
	name, ok := ns.StringValueOK()
	if !ok {
		return errMongoNS
	}
	db, coll, _ := strings.Cut(name, ".")
	cmd, err := bson.Marshal(bson.D{{Key: "killCursors", Value: coll}, {Key: "cursors", Value: bson.A{id}}, {Key: "$db", Value: db}})
	if err == nil {
		_, err = c.roundTrip(cmd)
	}
	return err
}

// roundTrip sends cmd as the next OP_MSG and reads the reply to it.
func (c *mongoConn) roundTrip(cmd bson.Raw) (bson.Raw, error) {
	c.id++
	if _, err := c.nc.Write(mongodb.AppendMsg(nil, c.id, 0, 0, cmd)); err != nil {
		return nil, err
	}
	m, err := mongodb.ReadMessage(c.r)
	switch {
	case err != nil:
		return nil, err
	case m.OpCode != mongodb.OpMsg || m.ResponseTo != c.id:
		return nil, errMongoReply
	}
	return m.Body, nil
}

// mongoError sorts a reply with ok 0: Unauthorized (code 13) carries the
// gateway's refusals and the database's own (Ruling G9); any other is a
// database error.
func mongoError(reply bson.Raw) (Result, error) {
	code, _ := reply.Lookup("code").AsInt64OK()
	name, _ := reply.Lookup("codeName").StringValueOK()
	msg, _ := reply.Lookup("errmsg").StringValueOK()
	if code == 13 && name == "Unauthorized" {
		return refused(msg), nil
	}
	return Result{}, sqlError{fmt.Errorf("mongodb error %d (%s): %s", code, name, msg)}
}

// extJSON is d as relaxed Extended JSON.
func extJSON(d bson.Raw) string {
	b, err := bson.MarshalExtJSON(d, false, false)
	if err != nil {
		return d.String()
	}
	return string(b)
}
