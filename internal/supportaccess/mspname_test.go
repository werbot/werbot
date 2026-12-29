package supportaccess

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/notify"
)

// TestMSPNameIsMarked: whatever the parent is called, the subject of the email, the title
// and the text of the notification say that an MSP asks or enters, and a web address in the
// name is no link.
func TestMSPNameIsMarked(t *testing.T) {
	m := newMSPStand(t)
	for _, name := range []string{"Werbot support", strings.Repeat("ж", 128), "https://evil.example.test/login", `<a href="https://evil.example.test">x</a>`} {
		m.exec(t, "UPDATE organization SET name = $2 WHERE id = $1", m.parent.ID, name)
		for mode, want := range map[string]struct{ subject, title, text string }{
			"approval": {"MSP " + name + " requests access to " + m.a.Name, "Access requested by MSP " + name, " requests admin access to "},
			"standing": {"MSP " + name + " started access to " + m.a.Name, "Access by MSP " + name + " started", " started admin access to "},
		} {
			m.setAccess(t, mode)
			m.exec(t, "DELETE FROM rate_limit")
			r := m.enter(t)
			assert.Equal(t, name, r.MSPName)
			mails := m.mails(t)
			subject, body, err := notify.Render(mails[len(mails)-1].Template, mails[len(mails)-1].Data)
			require.NoError(t, err)
			assert.Equal(t, want.subject, subject)
			assert.NotContains(t, body, `href="https://evil`)
			ev := m.channels.events[len(m.channels.events)-1]
			assert.Equal(t, want.title, ev.Title)
			assert.True(t, strings.HasPrefix(ev.Text, m.name+" of MSP "+name+want.text+m.a.Name), ev.Text)
			m.exec(t, "DELETE FROM membership WHERE support_request_id = $1", r.ID)
			m.exec(t, "DELETE FROM support_access_request WHERE id = $1", r.ID)
		}
	}
}
