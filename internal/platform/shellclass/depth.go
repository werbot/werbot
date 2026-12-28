package shellclass

import (
	"errors"
	"io"
	"runtime"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Bounds of what stands inside each other in one text. The parser and every walk over its
// tree call themselves once more for each level, so without them a short text takes much of
// the memory of the process for the stack alone. No text a person writes comes near them.
const (
	shortText = 1 << 10  // a text up to this length cannot go deep
	maxFrames = 16 << 10 // calls of the parser inside each other
	maxNodes  = 4 << 10  // nodes of the tree inside each other, as in a chain of pipes
)

var errDeep = errors.New("shellclass: nested too deep")

// parseBounded parses src, or fails when it goes deeper than the bounds.
func parseBounded(src string) (*syntax.File, error) {
	p := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.KeepComments(true))
	if len(src) <= shortText {
		return p.Parse(strings.NewReader(src), "")
	}
	f, err := p.Parse(shallow{strings.NewReader(src)}, "")
	if err == nil && deep(f) {
		return nil, errDeep
	}
	return f, err
}

// shallow gives a text to a parser until that has gone too deep. The parser asks for 1 KiB
// at a time and from where it stands, so it goes at most the levels of 1 KiB deeper.
type shallow struct{ io.Reader }

func (s shallow) Read(b []byte) (int, error) {
	if runtime.Callers(maxFrames, make([]uintptr, 1)) > 0 {
		return 0, errDeep
	}
	return s.Reader.Read(b)
}

// deep reports more than maxNodes nodes inside each other: the parser reads a chain in a
// loop, but what it returns is as deep as the chain is long.
func deep(f *syntax.File) bool {
	depth, found := 0, false
	syntax.Walk(f, func(n syntax.Node) bool {
		if n == nil { // the end of a node
			depth--
			return true
		}
		depth++
		found = found || depth > maxNodes
		return !found
	})
	return found
}
