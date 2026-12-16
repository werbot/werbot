package sdk

import (
	"context"
	"io"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk/gateway"
)

// OutputFilter rewrites what the target of a gateway session sends to the
// client (PII masking). Modules implement OutputFilter: its method set is
// frozen in v1.
type OutputFilter interface {
	// Feature gates the filter: the core asks it only while Feature is
	// enforced.
	Feature() Feature
	// Session returns the filter of s, or nil, nil when no rule applies to
	// s. The core asks once per session, after the policy allowed s and
	// before the server started it: s carries no Secret and its ID is zero.
	// An error or a panic refuses s.
	Session(ctx context.Context, s gateway.Session) (SessionFilter, error)
}

// SessionFilter filters the output of one session. Modules implement
// SessionFilter: its method set is frozen in v1.
type SessionFilter interface {
	// Stream returns a writer that writes the filtered output stream
	// (terminal, stdout, stderr) to dst; Close writes the held tail.
	Stream(dst io.Writer) io.WriteCloser
	// Cell filters a database cell or document value of column; it returns
	// v itself when nothing changed.
	Cell(column string, v []byte) []byte
	// JSON filters a JSON document: a search answer, an MCP message, a
	// query log line.
	JSON(v []byte) ([]byte, error)
}

// TextMasker masks text of organization orgID before it leaves the server
// for an LLM; an error sends nothing.
type TextMasker func(ctx context.Context, orgID uuid.UUID, text string) (string, error)
