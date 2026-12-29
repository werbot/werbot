package app

import (
	"context"
	"net"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/riverqueue/river"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/principal"
)

// organizationService serves OrganizationService from the handlers of the
// domains that share it.
type organizationService struct {
	*orgdomain.Handler
	*instance.OrgHandler
	*orglife.LifecycleHandler
}

// mountOrganizations registers OrganizationService and InstanceService on mux.
func (s *services) mountOrganizations(mux *http.ServeMux, opts ...connect.HandlerOption) {
	mux.Handle(werbotv1connect.NewOrganizationServiceHandler(
		organizationService{orgdomain.NewHandler(s.Domains), instance.NewOrgHandler(s.instance), orglife.NewLifecycleHandler(s.life)}, opts...))
	mux.Handle(werbotv1connect.NewInstanceServiceHandler(instance.NewHandler(s.instance), opts...))
}

// newOrganizations builds what suspends, deletes and creates organizations.
func (s *services) newOrganizations() {
	s.life = s.lifecycle()
	s.instance = instance.New(s.pool, s.Identity, s.life, s.Support, instanceAudit{s.Audit})
	s.instance.Limits, s.life.RestoreLimit = s.Limits, s.instance.RestoreLimit
}

// registerIdle adds the jobs that delete idle organizations and returns the periodic one.
// They send through mailer, which must have a mail server (cfg.SMTP), else nobody is warned.
func (s *services) registerIdle(workers *river.Workers, cfg config.Config, mailer notify.Mailer) []*river.PeriodicJob {
	deps := orglife.IdleDeps{Cloud: s.Limits.Cloud, Emails: emailQueue{s, s.Box}, WebURL: cfg.WebURL,
		Plan: func(ctx context.Context, orgID uuid.UUID) (orglife.IdlePlan, error) {
			return s.Limits.ForDeletion(ctx, orgID)
		}}
	if cfg.SMTP.Host != "" {
		deps.Send = func(ctx context.Context, to, template string, data map[string]string) error {
			subject, html, err := notify.Render(template, data)
			if err != nil {
				return err
			}
			return mailer.Send(ctx, to, subject, html)
		}
	}
	return orglife.RegisterIdle(workers, orglife.NewIdle(s.life, deps, s.Logger))
}

func (s *services) lifecycle() *orglife.Lifecycle {
	return orglife.NewLifecycle(s.pool, s.Stores, s.registries.Locks.HoldWindows, s.Identity.RevokeOrgSessions, s.Support, s.Logger)
}

// instanceAudit is the audit journal as an instance.Audit.
type instanceAudit struct{ svc *audit.Service }

func (a instanceAudit) ListInstanceEvents(ctx context.Context, p principal.Principal, action string, from, to *time.Time, page, pageSize int) ([]*werbotv1.AuditEvent, int, error) {
	events, next, err := a.svc.ListInstanceEvents(ctx, p, audit.Filter{Action: action, From: from, To: to, Page: page, PageSize: pageSize})
	if err != nil {
		return nil, 0, err
	}
	out := make([]*werbotv1.AuditEvent, len(events))
	for i, e := range events {
		if out[i], err = audit.ToProto(e); err != nil {
			return nil, 0, err
		}
	}
	return out, next, nil
}

// lookupTXT answers the domain challenges; DisableFeedDownloads replaces it
// with noTXT.
var lookupTXT orgdomain.LookupTXT = net.DefaultResolver.LookupTXT

// noTXT finds no record for any name and asks no DNS server.
func noTXT(_ context.Context, name string) ([]string, error) {
	return nil, &net.DNSError{Err: "domain lookups are off", Name: name, IsNotFound: true}
}
