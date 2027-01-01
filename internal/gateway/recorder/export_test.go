package recorder

import (
	"context"
	"errors"
	"os"
	"time"
)

// SetSync replaces the fsync of files and directories.
func (s *Spool) SetSync(f func(*os.File) error) { s.sync = f }

// Pass is what Run does before it waits: rounds until nothing more can be sent.
func (s *Spool) Pass(ctx context.Context) error {
	for {
		more, err := s.round(ctx)
		if err != nil {
			return err
		}
		if !more && !s.retry.IsZero() {
			s.retry = time.Time{} // the next Pass tries all again
			return errors.New("some of the spool is not sent")
		}
		if !more {
			return nil
		}
	}
}
