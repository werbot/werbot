package kubeproxy

import "testing"

// SetAccountDir makes dir the directory of the pod's service account in t.
func SetAccountDir(t testing.TB, dir string) {
	old := accountDir
	accountDir = dir
	t.Cleanup(func() { accountDir = old })
}
