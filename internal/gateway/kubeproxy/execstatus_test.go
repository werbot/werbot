package kubeproxy_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
)

// An exit code is one of 32 bits. What names another number, or none, is a failure
// without a code: cut to 32 bits it could read as 0, a success.
func TestExitCodeOfStatus(t *testing.T) {
	for named, code := range map[string]int{
		"1": 1, "255": 255, "2147483647": 1<<31 - 1, "-1": -1,
		"0": 0, "2147483648": 0, "4294967296": 0, "4294967297": 0, "none": 0, "": 0, // 0: without a code
	} {
		err := kubeproxy.ReadStatus(strings.NewReader(`{"status":"Failure","reason":"NonZeroExitCode","message":"it failed",` +
			`"details":{"causes":[{"reason":"ExitCode","message":"` + named + `"}]}}`))
		if code != 0 {
			require.Equal(t, &kubeproxy.ExitError{Code: code}, err, named)
			continue
		}
		require.Equal(t, &kubeproxy.StatusError{Code: 500, Reason: "NonZeroExitCode", Message: "it failed"}, err, named)
	}
}
