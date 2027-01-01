package recorder

import (
	"context"
	"os"
)

// SetSync replaces the fsync of files and directories.
func (s *Spool) SetSync(f func(*os.File) error) { s.sync = f }

// Pass is one delivery round of Run.
func (s *Spool) Pass(ctx context.Context) error { return s.pass(ctx) }
