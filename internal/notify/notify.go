// Package notify renders transactional emails and delivers them through the
// River email queue.
package notify

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"html/template"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/jobs"
)

// Mailer delivers one rendered email.
type Mailer interface {
	Send(ctx context.Context, to, subject, htmlBody string) error
}

// SendEmailArgs is the send_email job. Template is "invite", "owner_invited", "password_reset",
// "email_change", "email_taken", "account_deletion", "access_request", "access_requests_waiting", "access_decision", "break_glass",
// "agent_alert", "host_cert_expiring", "gateway_version_notice", "audit_sink_failing", "license_expiring",
// "license_over_limit", "support_access_requested", "support_access_emergency", "msp_access_started" or "org_idle_deleted" (or a module
// template of AddTemplate); SealedData is the secretbox-sealed JSON of the template data, so links with one-time
// tokens never sit in river_job in clear. Ref is what the email is about when
// somebody has to know that it was not sent (Worker.Failed).
type SendEmailArgs struct {
	To         string `json:"to"`
	Template   string `json:"template"`
	SealedData []byte `json:"sealed_data"`
	KeyID      string `json:"key_id"`

	Ref *uuid.UUID `json:"ref,omitempty"`
}

// Kind implements river.JobArgs.
func (SendEmailArgs) Kind() string { return "send_email" }

// urgent are the templates that go before all others: somebody waits for the link or for help,
// or hears that somebody else was let in.
var urgent = map[string]bool{"password_reset": true, "invite": true, "owner_invited": true, "email_change": true, "account_deletion": true, "break_glass": true, "support_access_emergency": true, "msp_access_started": true}

// InsertOpts routes every email job to the email queue, the urgent ones to its front.
func (a SendEmailArgs) InsertOpts() river.InsertOpts {
	opts := river.InsertOpts{Queue: jobs.QueueEmail, MaxAttempts: 5, Priority: 2}
	if urgent[a.Template] {
		opts.Priority = 1
	}
	return opts
}

//go:embed templates/*.html
var templateFS embed.FS

var subjects = map[string]func(d map[string]string) string{
	"invite":           func(d map[string]string) string { return d["inviter"] + " invited you to " + d["org"] + " on Werbot" },
	"owner_invited":    func(d map[string]string) string { return "The operator invited a new owner to " + d["org"] },
	"password_reset":   func(map[string]string) string { return "Reset your Werbot password" },
	"email_change":     func(map[string]string) string { return "Confirm your new Werbot email" },
	"email_taken":      func(map[string]string) string { return "Somebody asked to use your address on Werbot" },
	"account_deletion": func(map[string]string) string { return "Confirm deletion of your Werbot account" },
	"access_request":   func(d map[string]string) string { return d["requester"] + " requests access to " + d["resource"] },
	"access_requests_waiting": func(d map[string]string) string {
		return "Requests of " + d["requester"] + " that wait for your decision: " + d["count"]
	},
	"access_decision": func(d map[string]string) string { return "Your request for " + d["resource"] + " was " + d["status"] },
	"break_glass": func(d map[string]string) string {
		return "Break-glass access to " + d["resource"] + " by " + d["requester"]
	},
	"agent_alert": func(d map[string]string) string {
		return "Werbot: agent " + d["agent"] + " attempted " + d["classes"] + " on " + d["resource"]
	},
	"host_cert_expiring": func(map[string]string) string { return "Werbot: SSH host certificates expire soon" },
	"gateway_version_notice": func(d map[string]string) string {
		if d["refused"] != "" {
			return "Werbot gateways refused: update needed"
		}
		return "Werbot gateway update needed"
	},
	"audit_sink_failing": func(d map[string]string) string { return "Audit export is failing: " + d["sink"] },
	"license_expiring": func(d map[string]string) string {
		return "Werbot Enterprise license " + d["status"] + ": expires " + d["expires_at"]
	},
	"license_over_limit": func(map[string]string) string { return "Werbot Enterprise license limits exceeded" },
	"support_access_requested": func(d map[string]string) string {
		if d["msp"] != "" {
			return "MSP " + d["msp"] + " requests access to " + d["org"]
		}
		return "Support access requested for " + d["org"]
	},
	"msp_access_started":       func(d map[string]string) string { return "MSP " + d["msp"] + " started access to " + d["org"] },
	"org_idle_notice":          func(d map[string]string) string { return d["org"] + " will be deleted: sign in by " + d["until"] },
	"org_idle_deleted":         func(d map[string]string) string { return d["org"] + " was deleted: nobody used it" },
	"support_access_emergency": func(d map[string]string) string { return "Emergency support access to " + d["org"] + " started" },
}

// funcs are the functions of the core templates. lines splits a value of the
// data map, which holds strings only, into the items of a list.
var funcs = template.FuncMap{"lines": func(s string) []string { return strings.Split(s, "\n") }}

var templates = func() map[string]*template.Template {
	m := make(map[string]*template.Template, len(subjects))
	for name := range subjects {
		m[name] = template.Must(template.New("base.html").Funcs(funcs).ParseFS(templateFS, "templates/base.html", "templates/support_scope.html", "templates/msp_scope.html", "templates/"+name+".html")).
			Option("missingkey=error")
	}
	return m
}()

var lineBreaks = strings.NewReplacer("\r", " ", "\n", " ")

// mu guards templates, subjects and moduleTemplates: AddTemplate writes them
// while the server starts.
var mu sync.RWMutex

// Render returns the subject and HTML body of template filled with data. HTML
// is escaped; the subject is plain text with line breaks replaced by spaces.
func Render(name string, data map[string]string) (subject, html string, err error) {
	mu.RLock()
	t, ok := templates[name]
	mu.RUnlock()
	if !ok {
		return "", "", fmt.Errorf("notify: unknown template %q", name)
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", data); err != nil {
		return "", "", fmt.Errorf("notify: render %s: %w", name, err)
	}
	if subject, err = subjectOf(name, data); err != nil {
		return "", "", err
	}
	return lineBreaks.Replace(subject), buf.String(), nil
}
