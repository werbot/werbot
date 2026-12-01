package sshconnector

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
)

// TestSFTPOneSnapshotPerOp: the paths and the decision of one op read one
// snapshot (Ruling F1). A publish that replaces the deny rule of a folder by
// a rule with a new ID on the same folder, right after the op took its
// snapshot, still denies the op: both snapshots deny it.
func TestSFTPOneSnapshotPerOp(t *testing.T) {
	ruleB, textB := pathRule("deny", "uploads closed", "~/upload/**")
	e := newSFTPEnv(t, textB, ruleB)
	b := e.current()
	ruleA, textA := pathRule("deny", "uploads closed", "~/upload/**")
	e.setPolicy(textA, ruleA)
	mkdirs(t, e.home, "upload")
	var swap atomic.Bool
	h := e.hooks()
	h.Snapshot = func() gateway.SessionSnapshot {
		pol := e.current()
		if swap.CompareAndSwap(true, false) { // the publish lands after this take
			e.mu.Lock()
			e.policy = b
			e.mu.Unlock()
		}
		return e.pinned(pol)
	}
	e.start(h)
	swap.Store(true)
	requireDenied(t, e.c.Put("upload/x", []byte("x"), 1024), "uploads closed")
	requireMissing(t, filepath.Join(e.home, "upload", "x"))
	require.False(t, swap.Load(), "the op took no snapshot")
	require.NoError(t, e.end())
}

// TestSFTPRuleRevokesOpenHandle: a deny folder rule published while an
// upload into the folder is open refuses its next WRITE with the rule's
// message and logs the open as deny (Ruling F2); the file keeps only the
// bytes written before, and CLOSE ends the handle at the target.
func TestSFTPRuleRevokesOpenHandle(t *testing.T) {
	e := newSFTPEnv(t, "")
	mkdirs(t, e.home, "upload")
	e.start(e.hooks())
	h, err := e.c.Open("upload/x", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
	require.NoError(t, err)
	require.NoError(t, e.c.WriteAt(h, 0, []byte("a")))
	rule, text := pathRule("deny", "uploads closed", "~/upload/**")
	e.setPolicy(text, rule)
	requireDenied(t, e.c.WriteAt(h, 1, []byte("b")), "uploads closed")
	requireDenied(t, e.c.WriteAt(h, 1, []byte("b")), "uploads closed")
	require.NoError(t, e.c.Close(h))
	require.NoError(t, e.end())
	data, err := os.ReadFile(filepath.Join(e.home, "upload", "x"))
	require.NoError(t, err)
	require.Equal(t, "a", string(data))
	x := filepath.Join(e.home, "upload", "x")
	require.True(t, hasLine(recLines(e.rec), "open "+x+" [write] deny [path:"+rule.GetId()+"] err=uploads closed"), "%q", recLines(e.rec))
}

// TestSFTPApprovalRuleKeepsOpenHandle: an approval rule published while an
// upload is open asks for no approval in the middle of the transfer: the
// handle goes on, as a running exec does.
func TestSFTPApprovalRuleKeepsOpenHandle(t *testing.T) {
	e := newSFTPEnv(t, "")
	e.approve = func(context.Context, gateway.ApprovalInput, func(id, url string, timeout time.Duration) error) error {
		t.Error("an approval was asked for an open handle")
		return gateway.ErrApprovalDenied
	}
	e.start(e.hooks())
	h, err := e.c.Open("x", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
	require.NoError(t, err)
	e.setPolicy(approveWrite)
	require.NoError(t, e.c.WriteAt(h, 0, []byte("a")))
	require.NoError(t, e.c.Close(h))
	require.NoError(t, e.end())
}

// approveWrite is a command rule asking for an approval of a write op.
const approveWrite = `@id("command:c2")
@obligation("approval")
forbid (principal, action in [Werbot::Action::"ssh.sftp"], resource)
when { context.classes.containsAny(["write"]) }
unless { context.approval_granted };
`
