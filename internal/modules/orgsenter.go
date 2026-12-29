package modules

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
)

// Enter comes with the entry of a parent's admin in internal/supportaccess.
func (o hostOrgs) Enter(context.Context, uuid.UUID, string, time.Duration) (uuid.UUID, bool, error) {
	return uuid.Nil, false, connect.NewError(connect.CodeUnimplemented, errors.New("not implemented"))
}
