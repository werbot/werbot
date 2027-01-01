//go:build unix

package recorder_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// lossyDisk knows what of dir a power loss leaves at worst: the content of files whose
// fsync returned, under the names that the last fsync of their directory saw.
type lossyDisk struct {
	dir    string
	synced []syncedFile
	names  map[string]map[string]string // directory → name → content, or isDir
}

type syncedFile struct {
	info    os.FileInfo
	content string
}

const isDir = "\x00directory"

// sync is called after the fsync of f.
func (d *lossyDisk) sync(t *testing.T, f *os.File) {
	t.Helper()
	info, err := f.Stat()
	require.NoError(t, err)
	if !info.IsDir() {
		b, err := os.ReadFile(f.Name())
		require.NoError(t, err)
		d.synced = append(d.synced, syncedFile{info, string(b)})
		return
	}
	entries, err := os.ReadDir(f.Name())
	require.NoError(t, err)
	names := map[string]string{}
	for _, e := range entries {
		info, err := e.Info()
		require.NoError(t, err)
		names[e.Name()] = "" // written but not synced: the name with nothing in it
		if e.IsDir() {
			names[e.Name()] = isDir
		}
		for _, s := range d.synced { // the last one: an inode may be used again
			if os.SameFile(s.info, info) {
				names[e.Name()] = s.content
			}
		}
	}
	d.names[filepath.Clean(f.Name())] = names
}

// restore writes what is left of dir to dst.
func (d *lossyDisk) restore(t *testing.T, dir, dst string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dst, 0o700))
	for name, content := range d.names[dir] {
		if content == isDir {
			d.restore(t, filepath.Join(dir, name), filepath.Join(dst, name))
			continue
		}
		require.NoError(t, os.WriteFile(filepath.Join(dst, name), []byte(content), 0o600))
	}
}

// crash is the disk and the server at one moment, and what the spool had confirmed.
type crash struct {
	dir, what string
	server    *strictServer
	begun     int  // chunks whose Append had begun
	confirmed int  // chunks whose Append had returned
	ending    bool // End had begun
	ended     bool // End had returned
}

// A gateway that is killed, or loses its power, before or after any fsync or call of the
// server, in ordinary work and during a stop: the next one delivers an unbroken recording
// with every confirmed chunk, and the end if and only if there was one. The power loss is
// modelled (lossyDisk). The order is that of Pipeline.finish, so an end means that the
// recording has its last chunk.
func TestSpoolSurvivesCrashAnywhere(t *testing.T) {
	const chunks, drainAt = 6, 3
	for _, sending := range []bool{true, false} {
		t.Run(fmt.Sprintf("sending=%v", sending), func(t *testing.T) {
			dir, id, up := t.TempDir(), uuid.New(), newStrictServer()
			disk := &lossyDisk{dir: dir, names: map[string]map[string]string{}}
			now := crash{}
			var crashes []crash
			moment := func(what string) {
				killed, unpowered := now, now
				killed.dir, killed.what = filepath.Join(t.TempDir(), "spool"), "killed "+what
				require.NoError(t, os.CopyFS(killed.dir, os.DirFS(dir)))
				unpowered.dir, unpowered.what = filepath.Join(t.TempDir(), "spool"), "power lost "+what
				disk.restore(t, dir, unpowered.dir)
				killed.server, unpowered.server = up.clone(), up.clone()
				crashes = append(crashes, killed, unpowered)
			}
			up.called = func() { moment("at a call") }
			sp := openSpool(t, dir, up, 0)
			sp.SetSync(func(f *os.File) error {
				name := fmt.Sprintf("the fsync of %s, chunk %d", filepath.Base(f.Name()), now.begun-1)
				moment("before " + name)
				disk.sync(t, f)
				moment("after " + name)
				return nil
			})
			pass := func() {
				if sending {
					require.NoError(t, sp.Pass(t.Context()))
				}
			}
			for seq := range chunks {
				if seq == drainAt {
					sp.Drain()
				}
				now.begun++
				require.NoError(t, sp.Append(id, seq, make([]byte, 32), fmt.Appendf(nil, "chunk %d", seq)))
				now.confirmed++
				pass()
			}
			now.ending = true
			require.NoError(t, sp.End(id, "gateway_shutdown", nil, nil))
			now.ended = true
			pass()
			require.NoError(t, sp.Close(id))
			pass()
			moment("after all")
			if sending {
				require.True(t, up.finished[id])
				require.NoDirExists(t, filepath.Join(dir, id.String()))
			}

			require.Greater(t, len(crashes), 60)
			for _, c := range crashes {
				sp := openSpool(t, c.dir, c.server, 0)
				require.NoError(t, sp.Pass(t.Context()), c.what)
				require.NoDirExists(t, filepath.Join(c.dir, "rejected"), c.what)
				require.NoDirExists(t, filepath.Join(c.dir, id.String()), c.what)
				require.Zero(t, sp.Total(), c.what)
				got := c.server.chunks[id]
				require.GreaterOrEqual(t, len(got), c.confirmed, c.what)
				require.LessOrEqual(t, len(got), c.begun, c.what)
				for seq, gz := range got {
					require.Equal(t, fmt.Sprintf("chunk %d", seq), gz, c.what)
				}
				require.Equal(t, len(got) > 0, c.server.finished[id], c.what)
				if c.server.ends[id] != "" {
					require.Len(t, got, chunks, c.what)
				}
				if c.ended {
					require.Equal(t, "gateway_shutdown", c.server.ends[id], c.what)
				} else if !c.ending {
					require.Empty(t, c.server.ends, c.what)
				}
			}
		})
	}
}

// A crash in the middle of the removal of a delivered recording with chunks that
// state.json does not count: what is left is no shorter recording, which the server
// would refuse.
func TestSpoolCrashInRemoval(t *testing.T) {
	for _, first := range []string{"state.json", "00000000.chunk"} { // what finish removes first
		t.Run(first, func(t *testing.T) {
			dir, id, up := t.TempDir(), uuid.New(), newStrictServer()
			sp := openSpool(t, dir, up, 0)
			if first != "state.json" {
				sp.Drain()
			}
			_, _ = appendN(t, sp, id, 2)
			sp.Drain()
			for seq := 2; seq < 5; seq++ {
				require.NoError(t, sp.Append(id, seq, make([]byte, 32), []byte("gz")))
			}
			require.NoError(t, sp.Pass(t.Context())) // all sent, not closed yet
			left := filepath.Join(t.TempDir(), "spool")
			require.NoError(t, os.CopyFS(left, os.DirFS(dir)))
			require.NoError(t, os.Remove(filepath.Join(left, id.String(), first)))
			require.NoError(t, sp.Close(id))
			require.NoError(t, sp.Pass(t.Context()))
			require.True(t, up.finished[id])

			next := openSpool(t, left, up, 0)
			require.Zero(t, next.Total())
			require.NoError(t, next.Pass(t.Context()))
			require.NoDirExists(t, filepath.Join(left, "rejected"))
			require.NoDirExists(t, filepath.Join(left, id.String()))
		})
	}
}
