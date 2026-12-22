package dbproxy_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// The line of a request that acts as another identity upstream names it, an
// approved one names its approval, and the line of a long answer's start has its
// text under "command"; empty fields are left out.
func TestEntryIdentityFields(t *testing.T) {
	e := dbproxy.Entry{T: time.Second, Kind: "stream_start", Text: "GET /events", Decision: "allow", Method: "GET",
		Impersonated: &dbproxy.Impersonation{User: "werbot:alice", UID: "u-1", Groups: []string{"devs", "ops"}}, Approval: "ap-1"}
	assert.Equal(t, `{"t":1,"kind":"stream_start","decision":"allow","command":"GET /events","method":"GET",`+
		`"impersonated":{"user":"werbot:alice","uid":"u-1","groups":["devs","ops"]},"approval":"ap-1"}`, marshal(t, e))

	e.Impersonated, e.Approval = &dbproxy.Impersonation{User: "werbot:alice"}, ""
	assert.Equal(t, `{"t":1,"kind":"stream_start","decision":"allow","command":"GET /events","method":"GET",`+
		`"impersonated":{"user":"werbot:alice"}}`, marshal(t, e))
	assert.Equal(t, `{"t":0,"kind":"stream_start"}`, marshal(t, dbproxy.Entry{Kind: "stream_start"}))
}
