package app

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const copiedFiles = 2000

// copyTree is kubectl cp of 2000 files into the pod and back: the two trees
// have the same names and hashes.
func (k *kindStack) copyTree(t *testing.T, kc kubectl) {
	t.Helper()
	in, out := filepath.Join(t.TempDir(), "in"), filepath.Join(t.TempDir(), "out")
	for i := range copiedFiles {
		name := filepath.Join(in, fmt.Sprintf("d%d/f%d", i%20, i))
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o750))
		data := make([]byte, i) // every size from empty to 2 kB, random bytes
		_, _ = rand.Read(data)
		require.NoError(t, os.WriteFile(name, data, 0o600))
	}
	remote := "/data/" + uuid.NewString()
	t.Cleanup(func() { k.inPod(t, "rm -rf "+remote) })
	kc.ok(t, "cp", in, "web:"+remote)
	require.Equal(t, fmt.Sprint(copiedFiles), strings.TrimSpace(k.inPod(t, "find "+remote+" -type f | wc -l")))
	kc.ok(t, "cp", "web:"+remote, out)
	want := hashes(t, in)
	require.Len(t, want, copiedFiles)
	assert.Equal(t, want, hashes(t, out), "the tree came back as it was")
}

// hashes are the SHA-256 of the files below dir by their names in it.
func hashes(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close() //nolint:errcheck // read only
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := root.ReadFile(name)
		out[name] = sha256.Sum256(data)
		return err
	}))
	return out
}

// copyRetries: the shell form of kubectl cp --retries, with which a copy that
// broke off resumes, is a copy as `tar cf -` is: hashed into the journal, not
// recorded, and refused where a session may not transfer files. Every kubectl
// of the stand, for each has a form of its own.
func (k *kindStack) copyRetries(t *testing.T) {
	pod := "retries-" + uuid.NewString()[:8]
	image := strings.TrimSpace(k.kubectl(t, "-n", kindNamespace, "get", "pod", "web", "-o", "jsonpath={.spec.containers[0].image}"))
	k.kubectl(t, "-n", kindNamespace, "run", pod, "--restart=Never", "--image="+image, "--labels=app=retries", "--command", "--", "sleep", "900")
	t.Cleanup(func() { k.kubectl(t, "-n", kindNamespace, "delete", "pod", pod, "--grace-period=0", "--force") })
	k.kubectl(t, "-n", kindNamespace, "wait", "--for=condition=Ready", "pod/"+pod, "--timeout=2m")
	inPod := func(line string) string {
		return k.kubectl(t, "-n", kindNamespace, "exec", pod, "--", "sh", "-c", line)
	}
	// a tar that breaks off once, after 100 kB, when /tmp/break is there
	inPod(`dd if=/dev/urandom of=/tmp/big bs=1k count=512 2>/dev/null
mkdir -p /usr/local/sbin && printf '#!/bin/sh\nif rm /tmp/break 2>/dev/null; then /bin/tar "$@" | head -c 100000; else exec /bin/tar "$@"; fi\n' >/usr/local/sbin/tar && chmod +x /usr/local/sbin/tar`)
	want := strings.Fields(inPod("sha256sum /tmp/big"))[0]
	client := func(t *testing.T, bin kubectlBin, websocket bool) kubectl {
		t.Helper()
		kc := k.login(t, "prod")
		kc.kubectlBin, kc.websocket = bin, websocket
		return kc
	}
	fetch := func(t *testing.T, kc kubectl) (outcome, string) {
		t.Helper()
		into := filepath.Join(t.TempDir(), "big")
		r := kc.run(t, nil, "cp", "--retries=3", pod+":/tmp/big", into)
		data, err := os.ReadFile(into) //nolint:gosec // the copy
		if err != nil {
			return r, ""
		}
		sum := sha256.Sum256(data)
		return r, hex.EncodeToString(sum[:])
	}

	each := func(prefix string, run func(*testing.T, kubectlBin, bool)) {
		for _, bin := range k.kubectls {
			for _, websocket := range []bool{true, false} {
				t.Run(prefix+bin.version+"/"+protocols[websocket], func(t *testing.T) { run(t, bin, websocket) })
			}
		}
	}
	each("", func(t *testing.T, bin kubectlBin, websocket bool) {
		inPod("touch /tmp/break")
		since := k.now(t)
		r, got := fetch(t, client(t, bin, websocket))
		require.Zero(t, r.code, r.errOut)
		assert.Contains(t, r.out+r.errOut, "Resuming copy", "the copy was resumed")
		assert.Equal(t, want, got)
		for _, sid := range k.endRoots(t, since) {
			for _, child := range k.childrenOf(t, sid) {
				assert.Less(t, len(k.recorded(t, child.GetId()+".cast")), 4<<10, "no file of a copy in its recording, at most what tar says")
			}
			k.copiesHashed(t, sid, map[bool]string{true: http.MethodGet, false: http.MethodPost}[websocket])
		}
	})

	k.ruleOn(t) // a filtered session may not transfer files
	each("restricted/", func(t *testing.T, bin kubectlBin, websocket bool) {
		kc := client(t, bin, websocket)
		plain := kc.run(t, nil, "cp", pod+":/tmp/big", filepath.Join(t.TempDir(), "big"))
		require.Contains(t, plain.errOut, "werbot: file transfer is restricted for this session", "positive control: kubectl cp")
		r, got := fetch(t, kc)
		assert.NotEqual(t, want, got, "kubectl cp --retries took the file out")
		assert.Contains(t, r.errOut, "werbot: file transfer is restricted for this session")
	})
}

// copiesHashed checks the journal of a copy that resumed once: a line for each
// of its two commands, asked with method, hashed. kubectl leaves the second one as soon as it has
// read the end of the archive, maybe before the command ends: a copy that the
// gateway did not see whole has no hash.
func (k *kindStack) copiesHashed(t *testing.T, sid uuid.UUID, method string) {
	t.Helper()
	var lines []execLine
	for l := range strings.Lines(k.recorded(t, sid.String()+".querylog")) {
		var line execLine
		require.NoError(t, json.Unmarshal([]byte(l), &line))
		if strings.HasSuffix(line.Command, "/exec") {
			lines = append(lines, line)
		}
	}
	require.Len(t, lines, 2)
	for _, line := range lines {
		assert.True(t, strings.HasPrefix(line.Command, method+" "), "%s, want %s", line.Command, method)
	}
	assert.NotEmpty(t, lines[0].SHA256, "the part that broke off")
	if lines[1].SHA256 == "" {
		assert.Equal(t, "werbot: the connection was closed", lines[1].Error)
	}
	assert.NotZero(t, lines[1].RespBytes)
}
