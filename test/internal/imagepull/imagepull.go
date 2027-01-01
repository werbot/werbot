// Package imagepull pulls the images of a test stand with scripts/pull.sh, the
// one retry of image pulls that the Makefile uses too.
package imagepull

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// script is scripts/pull.sh, found from this source file: an Enterprise stand
// runs it from the module cache.
var script = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "scripts", "pull.sh")
}()

// Run runs the script with args (see its header) in env, nil for the
// environment of this process. The tries and the error of docker show on stderr.
func Run(ctx context.Context, env []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "sh", append([]string{script}, args...)...) //nolint:gosec // the script of this repository, arguments from the harness
	cmd.Env, cmd.Stderr = env, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pull of the images failed, see the output above: %s: %w", strings.Join(args, " "), err)
	}
	return nil
}
