package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// readLine writes prompt to stderr and reads one line from stdin. It reads one
// byte at a time so a later reader of stdin still sees the rest of the input.
func readLine(env Env, prompt string) (string, error) {
	if _, err := fmt.Fprint(env.Stderr, prompt); err != nil {
		return "", err
	}
	var line []byte
	b := make([]byte, 1)
	for {
		_, err := env.Stdin.Read(b)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if b[0] == '\n' {
			break
		}
		line = append(line, b[0])
	}
	return strings.TrimSpace(string(line)), nil
}
