package supportaccess

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/notify"
)

// TestSupportMailFailed: the request shows that an owner did not get the email, and
// both audit logs have one event about it, without the address of the owner. The
// access goes on.
func TestSupportMailFailed(t *testing.T) {
	s := newStand(t)
	r, err := s.create(s.ask(emergency))
	require.NoError(t, err)
	other, err := s.create(s.ask(by(s.newStaff(t, "Olaf"))))
	require.NoError(t, err)
	inOrg, inInstance := len(s.events(t, &s.a.ID)), len(s.events(t, nil))

	require.NoError(t, s.svc.MailFailed(t.Context(), uuid.New()), "a request that is gone")
	for range 2 { // the emails to two owners
		require.NoError(t, s.svc.MailFailed(t.Context(), r.ID))
	}
	failed := func(id uuid.UUID) bool {
		return one[bool](t, s, "SELECT mail_failed_at IS NOT NULL FROM support_access_request WHERE id = $1", id)
	}
	assert.True(t, failed(r.ID))
	assert.False(t, failed(other.ID))
	id := r.ID.String()
	assert.Equal(t, []event{{"support_access.notify_failed", "system", "support_access_request", id, nil,
		map[string]any{"support_request_id": id, "requester_name": s.name}}}, s.events(t, &s.a.ID)[inOrg:])
	assert.Equal(t, []event{{"instance.support_access.notify_failed", "system", "support_access_request", id, nil,
		map[string]any{"support_request_id": id, "org_id": s.a.ID.String()}}}, s.events(t, nil)[inInstance:])
	assert.Equal(t, 1, one[int](t, s, "SELECT count(*) FROM membership WHERE support_request_id = $1", r.ID))
}

// TestQueuedMailRenders: the data that the service queues fills the templates.
func TestQueuedMailRenders(t *testing.T) {
	s := newStand(t)
	_, err := s.create(s.ask())
	require.NoError(t, err)
	_, err = s.create(s.ask(by(s.newStaff(t, "Olaf")), emergency, func(in *NewRequest) { in.Ticket = "" }))
	require.NoError(t, err)
	mails := s.mails(t)
	require.Len(t, mails, 4)
	for i, want := range map[int]string{0: "Support access requested for " + s.a.Name, 2: "Emergency support access to " + s.a.Name + " started"} {
		subject, body, err := notify.Render(mails[i].Template, mails[i].Data)
		require.NoError(t, err)
		assert.Equal(t, want, subject)
		assert.Contains(t, body, `href="https://w.example.test/settings/support-access?id=`+mails[i].Ref.String()+`"`)
	}
}

// TestChannelText: a longer text is cut to 500 characters, the last of them … to show
// it. The reason goes last: who asks, for which organization and a ticket of usual
// length stay. Without channels nothing is queued there.
func TestChannelText(t *testing.T) {
	s := newStand(t)
	_, err := s.create(s.ask(func(in *NewRequest) { in.Reason = strings.Repeat("ж", 1000) }))
	require.NoError(t, err)
	require.Len(t, s.channels.events, 1)
	text := s.channels.events[0].Text
	assert.Len(t, []rune(text), 500)
	assert.True(t, strings.HasPrefix(text, s.name+" requests admin access to "+s.a.Name+" for 1h. Ticket: SUP-42. Reason: ж"), text)
	assert.True(t, strings.HasSuffix(text, "ж…"), text)
	s.svc.cfg.Channels = nil
	_, err = s.create(s.ask(by(s.newStaff(t, "Olaf"))))
	assert.NoError(t, err)
}

var errQueue = errors.New("queue")

// noEmails is a queue that takes nothing.
type noEmails struct{}

func (noEmails) EnqueueRefTx(context.Context, pgx.Tx, string, string, uuid.UUID, map[string]string) error {
	return errQueue
}

// TestQueueFailureRefuses: no access without its email.
func TestQueueFailureRefuses(t *testing.T) {
	s := newStand(t)
	before := s.all(t)
	s.svc.cfg.Emails = noEmails{}
	_, err := s.create(s.ask(emergency))
	require.ErrorIs(t, err, errQueue)
	assert.Equal(t, before, s.all(t))
}
