package notify

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The text for the customer. The window of the approval and docs/support-access.md
// have it word for word too.
const (
	supportSettings = "Support does not change your settings."
	supportCan      = "Support can see your resources, members, settings, sessions and audit log; test connections that you have set up; " +
		"connect to a resource only with access that a person in your organization gives"
	supportViews = "; watch session recordings and live sessions. Each view of a recording or a live session and each connection test " +
		"is written to your audit log."
	supportNoViews = ". Emergency access does not open session recordings or live sessions. Each connection test is written to your audit log."
	supportNotSee  = "Support does not see passwords, keys and other secrets, the text of commands and queries outside a recording, " +
		"or the full address of audit sinks and MCP servers."
	supportCannot = "Support cannot change resources, addresses, logins or gateways; change members, roles, teams or sign-in; " +
		"change policies, retention or legal holds; create keys or agents; approve requests; delete anything; " +
		"export recordings, the audit log or reports."
)

func supportData() map[string]string {
	return map[string]string{"org": "Acme <1>", "requester": "Sam", "reason": "<script>x</script>", "ticket": "SUP <42>", "role": "admin",
		"duration": "1h", "expires_at": "2026-12-23T10:00:00Z", "url": "https://w.example.test/settings/support-access?id=1"}
}

var tag = regexp.MustCompile(`<[^>]*>`)

const supportDenial = "If an owner denies the request, support cannot start an emergency access for 24 hours."

// TestSupportMailSaysWhatIsAllowed: both emails say word for word what support can and
// cannot do; that of an emergency access says that recordings stay closed.
func TestSupportMailSaysWhatIsAllowed(t *testing.T) {
	for name, views := range map[string]string{"support_access_requested": supportViews, "support_access_emergency": supportNoViews} {
		_, html, err := Render(name, supportData())
		require.NoError(t, err)
		text := tag.ReplaceAllString(html, "")
		for _, p := range []string{supportSettings, supportCan + views, supportNotSee, supportCannot} {
			assert.Contains(t, "\n"+text, "\n"+p+"\n", "%s: a paragraph of its own", name)
		}
		assert.NotContains(t, text, "you can ignore it")
		if name == "support_access_requested" {
			assert.Contains(t, text, "There is no access until an owner approves")
			assert.Contains(t, text, supportDenial)
		} else {
			assert.Contains(t, text, "No owner has approved it")
			assert.Contains(t, text, "An owner can revoke it before")
			assert.NotContains(t, text, supportDenial)
		}
	}
}

// TestSupportPageSaysWhatIsAllowed: docs/support-access.md has the same paragraphs as
// a quote, and the sentences about emergency access.
func TestSupportPageSaysWhatIsAllowed(t *testing.T) {
	raw, err := os.ReadFile("../../docs/support-access.md")
	require.NoError(t, err)
	page := strings.NewReplacer("> ", "", "**", "").Replace(string(raw))
	for _, p := range []string{supportSettings, supportCan + supportViews, supportNotSee, supportCannot} {
		assert.Contains(t, page, "\n"+p+"\n")
	}
	noViews, _, _ := strings.Cut(strings.TrimPrefix(supportNoViews, ". "), ". ")
	assert.Contains(t, page, noViews)
	assert.Contains(t, page, supportDenial)
}

// TestNotifySubjects: subjects, required fields and escaping of both emails.
func TestNotifySubjects(t *testing.T) {
	for name, want := range map[string]string{"support_access_requested": "Support access requested for Acme <1>",
		"support_access_emergency": "Emergency support access to Acme <1> started"} {
		subject, html, err := Render(name, supportData())
		require.NoError(t, err)
		assert.Equal(t, want, subject)
		for _, s := range []string{"Acme &lt;1&gt;", "Reason: &lt;script&gt;x&lt;/script&gt;", "Ticket: SUP &lt;42&gt;", "2026-12-23T10:00:00Z",
			`href="https://w.example.test/settings/support-access?id=1"`} {
			assert.Contains(t, html, s, name)
		}
		assert.NotContains(t, html, "<script>")
		for key := range supportData() {
			data := supportData()
			delete(data, key)
			_, _, err := Render(name, data)
			if name != "support_access_emergency" || key != "duration" {
				assert.Error(t, err, "%s needs %s", name, key)
			}
		}
		data := supportData()
		data["ticket"] = ""
		_, html, err = Render(name, data)
		require.NoError(t, err)
		assert.NotContains(t, html, "Ticket")
	}
}

type badMailer struct{ err error }

func (m badMailer) Send(context.Context, string, string, string) error { return m.err }

// TestWorkerTellsFailed: Failed gets the reference of an email that is given up: after
// the last attempt or when it can never be sent. Before that, without a reference,
// after success and when River hands the job of a server that stops to another one it is
// not told.
func TestWorkerTellsFailed(t *testing.T) {
	box, ref, smtp := newBox(t, 1), uuid.New(), errors.New("550 owner@example.test refused")
	good := sealed(t, box, map[string]string{"url": "https://w.example/x", "name": "Ann"})
	good.Ref = &ref
	plain, unopenable, unknown := good, good, good
	plain.Ref, unopenable.KeyID, unknown.Template = nil, "other", "nope"
	stopped, stop := context.WithCancel(t.Context())
	stop()
	late, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	for name, tc := range map[string]struct {
		ctx     context.Context
		args    SendEmailArgs
		attempt int
		err     error
		told    bool
	}{
		"last attempt":      {t.Context(), good, 5, smtp, true},
		"one before":        {t.Context(), good, 4, smtp, false},
		"sent":              {t.Context(), good, 5, nil, false},
		"no reference":      {t.Context(), plain, 5, smtp, false},
		"cannot be opened":  {t.Context(), unopenable, 1, nil, true},
		"cannot be written": {t.Context(), unknown, 1, nil, true},
		"server stops":      {stopped, good, 5, context.Canceled, false},
		"no stop":           {t.Context(), good, 5, context.Canceled, true},
		"stops, no answer":  {stopped, good, 5, errors.New("read tcp: i/o timeout"), true},
		"stops, no key":     {stopped, unopenable, 1, nil, true},
		"time is over":      {late, good, 5, context.DeadlineExceeded, true},
	} {
		var told []uuid.UUID
		w := NewWorker(badMailer{tc.err}, box)
		w.Failed = func(ctx context.Context, ref uuid.UUID) error {
			told = append(told, ref)
			return ctx.Err()
		}
		job := &river.Job[SendEmailArgs]{JobRow: &rivertype.JobRow{Attempt: tc.attempt, MaxAttempts: 5}, Args: tc.args}
		err := w.Work(tc.ctx, job)
		if tc.told {
			assert.Equal(t, []uuid.UUID{ref}, told, name)
			assert.Error(t, err, name)
		} else {
			assert.Empty(t, told, name)
			assert.ErrorIs(t, err, tc.err, name)
		}
		assert.False(t, isSnooze(err), name)
	}

	w := NewWorker(badMailer{smtp}, box)
	w.Failed = func(context.Context, uuid.UUID) error { return errors.New("no database") }
	job := &river.Job[SendEmailArgs]{JobRow: &rivertype.JobRow{Attempt: 5, MaxAttempts: 5}, Args: good}
	assert.True(t, isSnooze(w.Work(t.Context(), job)), "not recorded: the job is not given up")
	w.Failed = nil
	assert.ErrorIs(t, w.Work(t.Context(), job), smtp, "nobody to tell")
}

func isSnooze(err error) bool {
	_, ok := errors.AsType[*river.JobSnoozeError](err)
	return ok
}

// TestSupportFooter: other emails keep their last line.
func TestSupportFooter(t *testing.T) {
	_, html, err := Render("password_reset", map[string]string{"url": "u", "name": "Ann"})
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(html, "If you did not expect this email, you can ignore it."))
}

// The text about an admin of the parent organization, for the customer. The window of the
// approval has it word for word too.
var mspScope = []string{"An MSP admin does not change your settings.",
	"An MSP admin can see your resources, members, policies, settings, sessions and audit log; test connections that you have set up; " +
		"connect to a resource only with access that a person in your organization gives" + supportViews,
	"An MSP admin does not see passwords, keys and other secrets, the text of commands and queries outside a recording, " +
		"or the full address of audit sinks and MCP servers.",
	strings.Replace(supportCannot, "Support", "An MSP admin", 1),
	"For daily work, invite the person as an ordinary member of your organization instead."}

// TestMSPMailSaysWhatIsAllowed: both emails about an entry from the parent organization
// name it, say word for word what its admin can and cannot do and never speak of support.
func TestMSPMailSaysWhatIsAllowed(t *testing.T) {
	for name, c := range map[string]struct{ subject, begin string }{
		"support_access_requested": {"MSP North <2> requests access to Acme <1>", "There is no access until an owner approves"},
		"msp_access_started":       {"MSP North <2> started access to Acme <1>", "No owner had to approve it, because standing access is on"},
	} {
		data := supportData()
		data["msp"], data["ticket"] = "North <2>", ""
		data["url"] = "https://w.example.test/x"
		subject, html, err := Render(name, data)
		require.NoError(t, err)
		assert.Equal(t, c.subject, subject)
		assert.Contains(t, html, "&lt;script&gt;x&lt;/script&gt;")
		assert.NotContains(t, html, "<script>")
		text := tag.ReplaceAllString(html, "")
		for _, p := range mspScope {
			assert.Contains(t, "\n"+text, "\n"+p+"\n", "%s: a paragraph of its own", name)
		}
		for _, s := range []string{"Sam of North &lt;2&gt;, the parent organization of Acme &lt;1&gt;", c.begin,
			"every entry from North &lt;2&gt; needs an approval for 24 hours", "2026-12-23T10:00:00Z", data["url"]} {
			assert.Contains(t, text+html, s, name)
		}
		assert.NotContains(t, strings.ToLower(text), "support", name)
	}
	data := supportData()
	_, _, err := Render("msp_access_started", data)
	assert.Error(t, err, "it needs the name of the parent")
}
