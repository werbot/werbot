package pgconnector

import (
	"io"

	"github.com/jackc/pgx/v5/pgproto3"
)

// farewell tells the client with a FATAL 57P01 why the gateway ends its session. The
// protocol allows it between any two messages, so it waits for the one on its way. What
// the database still sends after it is dropped.
func (o *clientWriter) farewell(text string) {
	b := fatalResponse("57P01", text)
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, err := o.w.Write(b); err == nil {
		_ = o.w.Flush() // the session ends right after
	}
	o.w.Reset(io.Discard)
}

// fatalResponse is a FATAL of the gateway with SQLSTATE code.
func fatalResponse(code, msg string) []byte {
	b, _ := (&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: code, Message: gatewayPrefix + " " + msg}).Encode(nil)
	return b
}
