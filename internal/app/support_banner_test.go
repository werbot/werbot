package app

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

type bannerLine struct {
	RequestID string    `json:"requestId"`
	ExpiresAt time.Time `json:"expiresAt"`
	User      string    `json:"user"`
	Emergency bool      `json:"emergency"`
}

// banner is the support access in the answer of GetSession to hc, by the raw JSON too.
func (s *supportRPC) banner(t *testing.T, hc *http.Client) (lines []bannerLine, raw string) {
	t.Helper()
	var body struct {
		SupportAccess json.RawMessage `json:"supportAccess"`
	}
	require.NoError(t, json.Unmarshal([]byte(s.ok(t, hc, "/werbot.v1.AuthService/GetSession", "{}")), &body))
	if body.SupportAccess != nil {
		require.NoError(t, json.Unmarshal(body.SupportAccess, &lines))
	}
	return lines, string(body.SupportAccess)
}

// TestSupportBanner: on a built server every member of the customer sees who works
// there for support and until when, support too, without an address. Nobody else does,
// and nobody after the end.
func TestSupportBanner(t *testing.T) {
	s := startSupportRPC(t)
	c := s.customer
	s.exec(t, "UPDATE support_access_request SET emergency = true WHERE id = $1", s.request)
	s.ok(t, s.samHome, requestAccess, askFor(c.ID))
	id := s.open(t)
	lines, _ := s.banner(t, s.owner)
	require.Len(t, lines, 1, "a request that waits is no access")
	s.ok(t, s.owner, approveSupport, byID(id))

	var ends time.Time
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT expires_at FROM support_access_request WHERE id = $1", id).Scan(&ends))
	inside := clientIn(t, s.sys, c.ID, s.sam)
	members := map[string]*http.Client{"owner": s.owner, "admin": clientIn(t, s.sys, c.ID, c.Admin), "member": clientIn(t, s.sys, c.ID, c.Member),
		"support": s.support, "the person": inside}
	for who, hc := range members {
		lines, raw := s.banner(t, hc)
		require.Len(t, lines, 2, who)
		assert.Equal(t, []any{id.String(), s.name, false}, []any{lines[0].RequestID, lines[0].User, lines[0].Emergency}, "%s: the next one to end first", who)
		assert.True(t, ends.Equal(lines[0].ExpiresAt), who)
		assert.Equal(t, []any{s.request.String(), true}, []any{lines[1].RequestID, lines[1].Emergency}, who)
		assert.NotContains(t, raw, "@", who)
	}
	for _, hc := range []*http.Client{s.samHome, clientIn(t, s.sys, s.other.ID, s.other.Owner)} {
		lines, _ = s.banner(t, hc)
		assert.Empty(t, lines, "of another organization")
	}

	s.ok(t, s.samHome, endSupport, byID(id))
	lines, _ = s.banner(t, members["member"])
	require.Len(t, lines, 1)
	assert.Equal(t, s.request.String(), lines[0].RequestID)
	dbtest.EndSupport(t, s.pool, s.request)
	lines, _ = s.banner(t, members["member"])
	assert.Empty(t, lines)
}

// TestSupportChannelsAdapter: the services of the server hand the event about a request
// to the approval channels of the modules, with its texts and without an address or an
// approval. Without channels, or without modules, nothing is queued.
func TestSupportChannelsAdapter(t *testing.T) {
	s := newSupportWired(t, deadMailServer(t))
	jobs := func() int { return countRows(t, s.sys, "SELECT count(*) FROM river_job WHERE kind = 'notify.channel'") }
	s.request(t, false)
	s.modules = channelHost(t, s.pool, s.Access)
	s.request(t, false)
	require.Zero(t, jobs())

	s.modules = channelHost(t, s.pool, s.Access, quietModule)
	r := s.request(t, true)
	require.Equal(t, 1, jobs())
	var args, org, kind, title, text, url string
	var approval *string
	var recipients []string
	require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT args::text, args->>'org_id', args->'n'->>'Kind', args->'n'->>'Title', args->'n'->>'Text',
		args->'n'->>'URL', args->>'approval_id', ARRAY(SELECT jsonb_array_elements_text(args->'n'->'Recipients')) FROM river_job WHERE kind = 'notify.channel'`).
		Scan(&args, &org, &kind, &title, &text, &url, &approval, &recipients))
	assert.Equal(t, []any{s.a.ID.String(), sdk.NotifySupportAccess, "Emergency support access", "https://w.example.test/settings/support-access?id=" + r.ID.String()},
		[]any{org, kind, title, url})
	assert.Contains(t, text, r.RequesterName+" started emergency member access to "+s.a.Name+" until ")
	assert.Equal(t, []string{s.a.Owner.String()}, recipients)
	assert.Nil(t, approval)
	assert.NotContains(t, args, "@")
}
