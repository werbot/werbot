package gateway_test

import (
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// shedSFTP writes the input into a file, many requests at a time as OpenSSH does.
func shedSFTP(t *testing.T) ([]byte, sendFunc, sizeFunc, gotFunc) {
	sshtest.SFTPServer(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	tg := sshtest.StartTarget(t, gateway.ShedSecret, nil, sshtest.SFTP(home))
	name := filepath.Join(home, "in")
	got := func(t *testing.T) []byte {
		t.Helper()
		last := int64(-1)
		require.Eventually(t, func() bool { // the server of the target ends after the connection
			fi, err := os.Stat(name)
			same := err == nil && fi.Size() == last
			if err == nil {
				last = fi.Size()
			}
			return same
		}, 10*time.Second, 200*time.Millisecond)
		b, err := os.ReadFile(name)
		require.NoError(t, err)
		return b
	}
	return sshConfig(t, tg.Addr), sendSFTP, sizeOf(name), got
}

type channelRW struct {
	io.Reader
	io.Writer
}

func sendSFTP(_ *testing.T, c *gossh.Client, in io.Reader) error {
	s, err := c.NewSession()
	if err != nil {
		return err
	}
	w, _ := s.StdinPipe()
	r, _ := s.StdoutPipe()
	if err := s.RequestSubsystem("sftp"); err != nil {
		return err
	}
	sc, err := sftptest.NewClient(channelRW{r, w})
	if err != nil {
		return err
	}
	h, err := sc.Open("in", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
	if err != nil {
		return err
	}
	return writeAll(channelRW{r, w}, h, in)
}

// writeAll sends in to the open file h, 32 requests ahead of their answers.
func writeAll(rw channelRW, h string, in io.Reader) error {
	const chunk = 32 << 10
	ahead := make(chan struct{}, 32)
	broken := make(chan error, 1)
	go func() {
		for {
			var n [4]byte
			_, err := io.ReadFull(rw, n[:])
			if err == nil {
				_, err = io.CopyN(io.Discard, rw, int64(binary.BigEndian.Uint32(n[:])))
			}
			if err != nil {
				broken <- err
				return
			}
			<-ahead
		}
	}()
	data := make([]byte, chunk)
	for i := uint32(0); ; i++ {
		if _, err := io.ReadFull(in, data); err != nil {
			return err
		}
		p := binary.BigEndian.AppendUint32([]byte{6}, 1000+i)              // WRITE
		p = append(binary.BigEndian.AppendUint32(p, uint32(len(h))), h...) //nolint:gosec // a short handle
		p = binary.BigEndian.AppendUint64(p, uint64(i)*chunk)
		p = append(binary.BigEndian.AppendUint32(p, chunk), data...)
		select {
		case ahead <- struct{}{}:
		case err := <-broken:
			return err
		}
		if _, err := rw.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(p))), p...)); err != nil { //nolint:gosec // one chunk
			return err
		}
	}
}
