package sftptest_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

func start(t *testing.T) (*sftptest.Client, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c, err := sftptest.NewClient(sftptest.StartServer(t, sshtest.SFTPServer(t), home))
	if err != nil {
		t.Fatal(err)
	}
	return c, home
}

// TestClient runs every request of the client against OpenSSH sftp-server.
func TestClient(t *testing.T) {
	c, home := start(t)
	data := bytes.Repeat([]byte("0123456789"), 5000)
	require.NoError(t, c.Put("a.txt", data, 4096))
	got, err := c.Get("a.txt", 3000)
	require.NoError(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("Get returned other bytes than Put wrote")
	}
	h, err := c.Open("a.txt", sftptest.FlagRead)
	require.NoError(t, err)
	if _, err := c.ReadAt(h, uint64(len(data)), 10); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt past the end: %v, want io.EOF", err)
	}
	require.NoError(t, c.Chmod(h, 0o600))
	require.NoError(t, c.Close(h))
	if fi, _ := os.Stat(filepath.Join(home, "a.txt")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v after Chmod", fi.Mode())
	}

	require.NoError(t, c.Mkdir("d"))
	require.NoError(t, c.Rename("a.txt", "d/b.txt"))
	require.NoError(t, c.Symlink("d/b.txt", "l"))
	require.NoError(t, c.Hardlink("d/b.txt", "d/c.txt"))
	require.NoError(t, c.Stat("l"))
	require.NoError(t, c.Lstat("l"))
	if dst, _ := os.Readlink(filepath.Join(home, "l")); dst != "d/b.txt" {
		t.Fatalf("link points at %q", dst)
	}
	require.NoError(t, c.Remove("d/c.txt"))

	var se *sftptest.StatusError
	if err := c.Stat("nope"); !errors.As(err, &se) || se.Code != 2 {
		t.Fatalf("Stat of a missing file: %v, want status 2", err)
	}
}
