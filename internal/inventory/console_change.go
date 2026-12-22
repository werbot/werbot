package inventory

import (
	"context"
	"errors"

	"github.com/werbot/werbot/internal/connector"
)

// checkConsoleChange asks for FreshFactor before the config of a console (a
// type without kinds) is created or changed: the organization signs its
// members in to the address and with the attributes that config names. Any
// other type passes.
func (s *Service) checkConsoleChange(ctx context.Context, t connector.Type) error {
	if len(t.Kinds) > 0 {
		return nil
	}
	if s.FreshFactor == nil {
		return errors.New("inventory: no fresh factor check for consoles")
	}
	return s.FreshFactor(ctx)
}
