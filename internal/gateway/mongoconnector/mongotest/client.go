package mongotest

import (
	"io"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/connector/mongodb"
)

// Send writes cmd as an OP_MSG with requestID id and flags to w.
func Send(w io.Writer, id int32, flags uint32, cmd bson.D) error {
	_, err := w.Write(mongodb.AppendMsg(nil, id, 0, flags, doc(cmd)))
	return err
}

// Command sends cmd as an OP_MSG with requestID id on rw and returns its
// reply, which must answer id.
func Command(rw io.ReadWriter, id int32, cmd bson.D) (bson.Raw, error) {
	if err := Send(rw, id, 0, cmd); err != nil {
		return nil, err
	}
	m, err := mongodb.ReadMessage(rw)
	if err != nil {
		return nil, err
	}
	if m.ResponseTo != id {
		return nil, io.ErrUnexpectedEOF
	}
	return m.Body, nil
}
