//go:build sshd

package sshd_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// onlyUpload creates the path rule "only ~/upload/** for writes" for alice
// on tg, removed when the test ends, waits until the gateway holds it and
// returns its id.
func (h *harness) onlyUpload(t *testing.T, tg *target) string {
	id := h.pathRule(t, tg, "sftp-only-upload", "only", "write", "", "~/upload/**")
	h.awaitRules(t, tg)
	return id
}

// awaitRules waits until gw1 holds every rule made so far: a snapshot is
// whole, so once a probe path rule made now refuses a read in
// /werbot-probe (a directory that does not exist), the earlier rules are
// there too. The rules of the step before may still be on gw1, so only
// this probe's own message counts; reads keep the probe clear of the
// write-only rules of the steps.
func (h *harness) awaitRules(t *testing.T, tg *target) {
	t.Helper()
	message := "werbot probe of " + t.Name()
	h.pathRule(t, tg, "sftp-probe", "deny", "any", message, "/werbot-probe/**")
	await(t, "the rules on gw1", func() (string, bool) {
		out := h.exec(tg.name, "cat /werbot-probe/x")
		return out, strings.Contains(out, "Command denied: "+message)
	})
}

// pathRule creates a path rule for alice on tg, deleted when the test ends,
// and returns its id.
func (h *harness) pathRule(t *testing.T, tg *target, name, effect, access, message string, paths ...string) string {
	t.Helper()
	res, err := h.st.Edge.Policy.CreatePathRule(context.Background(), connect.NewRequest(&werbotv1.CreatePathRuleRequest{
		Name: name, Paths: paths, Access: access, Effect: effect, Message: message, Subjects: h.alice(), ResourceSelector: selector(tg)}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := h.st.Edge.Policy.DeletePathRule(context.Background(), connect.NewRequest(&werbotv1.DeletePathRuleRequest{Id: res.Msg.GetRule().GetId()}))
		require.NoError(t, err)
	})
	return res.Msg.GetRule().GetId()
}

// commandRule creates a command rule for alice on tg, deleted when the test ends.
func (h *harness) commandRule(t *testing.T, tg *target, name, effect string, classes ...string) {
	t.Helper()
	res, err := h.st.Edge.Policy.CreateCommandRule(context.Background(), connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
		Name: name, Classes: classes, Effect: effect, Subjects: h.alice(), ResourceSelector: selector(tg)}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := h.st.Edge.Policy.DeleteCommandRule(context.Background(), connect.NewRequest(&werbotv1.DeleteCommandRuleRequest{Id: res.Msg.GetRule().GetId()}))
		require.NoError(t, err)
	})
}

// alice and selector name alice on tg in a rule.
func (h *harness) alice() *werbotv1.Subjects {
	return &werbotv1.Subjects{Users: []string{h.st.AliceID.String()}}
}
func selector(tg *target) *werbotv1.ResourceSelector {
	return &werbotv1.ResourceSelector{ResourceIds: []string{tg.resource}}
}

// newestSession is the id and command of the newest session on tg.
func (h *harness) newestSession(t *testing.T, tg *target) (id, command string) {
	t.Helper()
	require.NoError(t, h.st.DB.QueryRow(context.Background(), `SELECT id::text, coalesce(command, '') FROM session
		WHERE resource_id = $1 ORDER BY started_at DESC LIMIT 1`, tg.resource).Scan(&id, &command))
	return id, command
}

// sftpSession is the id of the newest session on tg, which must be an sftp one.
func (h *harness) sftpSession(t *testing.T, tg *target) string {
	t.Helper()
	id, command := h.newestSession(t, tg)
	require.Equal(t, "internal:sftp", command, "the newest session is the sftp one")
	return id
}

// fileLine is a querylog line of kind file.
type fileLine struct {
	Kind      string   `json:"kind"`
	Command   string   `json:"command"`
	Classes   []string `json:"classes"`
	Bytes     int64    `json:"bytes"`
	SHA256    string   `json:"sha256"`
	Decision  string   `json:"decision"`
	PolicyIDs []string `json:"policy_ids"`
}

// querylog waits for the verified querylog of session id and returns its lines.
func (h *harness) querylog(t *testing.T, id string) []fileLine {
	t.Helper()
	var body []byte
	await(t, "verified querylog of "+id, func() (string, bool) {
		res, err := h.st.Edge.HTTP.Get(h.st.Edge.BaseURL + "/api/recordings/" + id + ".querylog")
		if err != nil {
			return err.Error(), false
		}
		defer res.Body.Close() //nolint:errcheck // test client
		body, err = io.ReadAll(res.Body)
		return fmt.Sprintf("%d %v %s", res.StatusCode, err, body),
			err == nil && res.StatusCode == http.StatusOK && res.Header.Get("X-Werbot-Recording-Verified") == "true"
	})
	var lines []fileLine
	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		var l fileLine
		require.NoError(t, json.Unmarshal(sc.Bytes(), &l), "a querylog line is JSON")
		lines = append(lines, l)
	}
	require.NoError(t, sc.Err(), "querylog of %s", id)
	return lines
}
