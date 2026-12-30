package orgkey

import (
	"context"
	"errors"
	"io"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
)

// Unavailable reports whether err, of a call of Keys, says nothing about the
// key or the value: the database refused or did not answer, the connection
// failed, or the caller left (context.Canceled). The same call may work later.
// Any other error means that the key is missing or that the key or the value
// is wrong.
func Unavailable(err error) bool {
	_, refused := errors.AsType[*pgconn.PgError](err)
	_, unconnected := errors.AsType[*pgconn.ConnectError](err)
	_, silent := errors.AsType[net.Error](err) // context.DeadlineExceeded too
	lost := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, pgconn.ErrConnClosed)
	return refused || unconnected || silent || lost || errors.Is(err, context.Canceled)
}
