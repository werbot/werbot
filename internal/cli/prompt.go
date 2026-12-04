package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// readLine writes prompt to stderr and reads one line from stdin. It reads one
// byte at a time so a later reader of stdin still sees the rest of the input.
// It returns ctx.Err() when ctx ends first, and io.EOF when the input ends
// before any byte (an empty line is "", nil).
func readLine(ctx context.Context, env Env, prompt string) (string, error) {
	if _, err := fmt.Fprint(env.Stderr, prompt); err != nil {
		return "", err
	}
	type result struct {
		line string
		err  error
	}
	done := make(chan result, 1)
	go func() { // a read cannot be interrupted; the leaked goroutine ends with the process
		var line []byte
		b := make([]byte, 1)
		for {
			n, err := env.Stdin.Read(b)
			if n > 0 {
				if b[0] == '\n' {
					break
				}
				line = append(line, b[0])
			}
			if err == io.EOF && len(line) == 0 {
				done <- result{err: io.EOF}
				return
			}
			if err != nil {
				if err != io.EOF {
					done <- result{err: err}
					return
				}
				break
			}
		}
		done <- result{line: strings.TrimSpace(string(line))}
	}()
	select {
	case r := <-done:
		return r.line, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
