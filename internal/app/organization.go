package app

import (
	"context"
	"net"
	"net/http"
	"time"

	"connectrpc.com/connect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/orglife"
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
	life := s.lifecycle()
	inst := instance.New(s.pool, s.Identity, life, s.Support, instanceAudit{s.Audit})
	inst.Limits, life.RestoreLimit = s.Limits, inst.RestoreLimit
	mux.Handle(werbotv1connect.NewOrganizationServiceHandler(
		organizationService{orgdomain.NewHandler(s.Domains), instance.NewOrgHandler(inst), orglife.NewLifecycleHandler(life)}, opts...))
	mux.Handle(werbotv1connect.NewInstanceServiceHandler(instance.NewHandler(inst), opts...))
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
