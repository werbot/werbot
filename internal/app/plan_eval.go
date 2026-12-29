package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/google/uuid"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/connector"
	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/connector/mysql"
	"github.com/werbot/werbot/internal/connector/postgres"
	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
)

// planEvaluator begins the evaluation of plans (access.PlanEvaluator). s.Policy
// and s.Inventory are read at call time: newServices sets them after access.
type planEvaluator struct{ s *services }

// BeginPlan reads the policy of p's agent from the caller's address now.
func (e planEvaluator) BeginPlan(ctx context.Context, p principal.Principal) (access.StepEvaluator, error) {
	if p.AgentID == nil {
		return nil, fmt.Errorf("plan step of a person: %w", apperr.ErrPermissionDenied)
	}
	pol, err := e.s.Policy.AgentPolicy(ctx, p.OrgID, *p.AgentID, clientip.From(ctx), time.Now())
	if err != nil {
		return nil, err
	}
	return stepEvaluator{pol: pol, inventory: e.s.Inventory, org: p.OrgID, read: map[uuid.UUID]inventory.Resource{}}, nil
}

// stepEvaluator decides the steps of a plan as the gateway would decide them
// for the agent of pol. read are the resources of the steps before.
type stepEvaluator struct {
	pol       policy.AgentPolicy
	inventory *inventory.Service
	org       uuid.UUID
	read      map[uuid.UUID]inventory.Resource
}

// stepOp is a step as the gateway would see it: the text its policy decides
// and the text it would ask an approval for. No approval may cover an
// uncoverable one: the gateway will build another text from the real request.
type stepOp struct {
	text, approval string
	uncoverable    bool
}

// EvaluateStep is the policy's decision on text run on resourceID: allow,
// approval (the approval obligation) or deny, with the text the gateway would
// ask an approval for (planText). A resource the agent cannot reach is
// apperr.ErrNotFound: the plan then names it unknown.
func (e stepEvaluator) EvaluateStep(ctx context.Context, resourceID uuid.UUID, text string) (access.StepEval, error) {
	return e.evaluate(ctx, resourceID, func(r inventory.Resource) (stepOp, error) {
		approval, err := planText(r, text)
		return stepOp{text: text, approval: approval}, err
	})
}

// EvaluateRequest is EvaluateStep of the request req (requestStep).
func (e stepEvaluator) EvaluateRequest(ctx context.Context, resourceID uuid.UUID, req access.PlanRequest) (access.StepEval, error) {
	return e.evaluate(ctx, resourceID, func(r inventory.Resource) (stepOp, error) { return requestStep(r, req) })
}

// evaluate decides the step that makeOp makes for the resource, once the agent
// reaches it.
func (e stepEvaluator) evaluate(ctx context.Context, resourceID uuid.UUID, makeOp func(inventory.Resource) (stepOp, error)) (access.StepEval, error) {
	r, err := e.resource(ctx, resourceID)
	if err != nil {
		return access.StepEval{}, err
	}
	op, err := makeOp(r)
	if err != nil {
		return access.StepEval{}, err
	}
	res, err := e.pol.TestCommand(ctx, resourceID, op.text)
	if err != nil {
		return access.StepEval{}, err
	}
	ev, err := stepEval(op.approval, res)
	if err == nil && op.uncoverable {
		ev.Decision = access.DecisionDeny
	}
	return ev, err
}

// resource is the resource id of a step, once the agent reaches it.
func (e stepEvaluator) resource(ctx context.Context, id uuid.UUID) (inventory.Resource, error) {
	if r, ok := e.read[id]; ok {
		return r, nil
	}
	if !e.pol.Reaches(id) {
		return inventory.Resource{}, fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	r, err := e.inventory.Get(ctx, e.org, id)
	if err != nil {
		return inventory.Resource{}, err
	}
	e.read[id] = r
	return r, nil
}

// errClassifierNotReady fails a plan whose query step the server's SQL
// parser could not classify yet: it warms up on the first query after a
// start, and a busy parser answers the same. The agent proposes it again.
var errClassifierNotReady = fmt.Errorf("query classifier is warming up or busy, try again later: %w", apperr.ErrUnavailable)

// stepEval is the step of approval text decided by res. A transient
// classification decides nothing: as a deny it would answer not_required
// for a write that needs an approval.
func stepEval(text string, res policy.CommandResult) (access.StepEval, error) {
	if res.Transient {
		return access.StepEval{}, errClassifierNotReady
	}
	return access.StepEval{Text: text, Classes: res.Classes, Decision: stepDecision(res.Decision)}, nil
}

// stepDecision is d as a plan step decision: a decision that obliges an
// approval (a deny the approval lifts) needs one, any other deny denies.
func stepDecision(d policy.Decision) string {
	switch {
	case slices.Contains(d.Obligations, policy.ObligationApproval):
		return access.DecisionApproval
	case !d.Allow:
		return access.DecisionDeny
	}
	return access.DecisionAllow
}

// planText is the text the gateway asks an approval for when text runs on
// r: a command as given; a query as dbproxy.ApprovalText of the operation the
// type's connector reads from what db_query sends, in the database the
// session starts in (the resource's database; redis "0"; mongodb the
// command's $db; elasticsearch none). A query that switches the database
// first gets another text, so its step matches nothing and asks again.
func planText(r inventory.Resource, text string) (string, error) {
	t, ok := connector.Lookup(r.Type)
	if _, exec := t.ExecAction(); !ok || exec {
		return text, nil
	}
	op, err := queryOp(r, text)
	if err != nil {
		return "", fmt.Errorf("query step: %v: %w", err, apperr.ErrInvalidArgument)
	}
	return dbproxy.ApprovalText(op), nil
}

// errAmbiguousPath refuses a request step the gateway answers with 400.
var errAmbiguousPath = fmt.Errorf("request step: ambiguous path: %w", apperr.ErrInvalidArgument)

// requestStep is the step of the request req to r, a site: its texts are those
// the gateway builds when the agent sends it, from the path and query as its
// HTTP server and its proxy read them. A path whose class depends on the body
// is uncoverable: a plan has only the hash of the body.
func requestStep(r inventory.Resource, req access.PlanRequest) (stepOp, error) {
	cfg, ok := r.Config.(*sitev1.Config)
	if !ok {
		return stepOp{}, fmt.Errorf("resource type %s does not support request steps: %w", r.Type, apperr.ErrInvalidArgument)
	}
	c, ok := sitequery.ForPreset(cfg.GetPreset())
	if !ok {
		return stepOp{}, fmt.Errorf("site: unknown preset %q", cfg.GetPreset())
	}
	u, err := url.ParseRequestURI(req.Path)
	if err != nil {
		return stepOp{}, errAmbiguousPath
	}
	path, ok := httpproxy.CanonicalPath(u.EscapedPath())
	if !ok {
		return stepOp{}, errAmbiguousPath
	}
	text, approval := c.StepText(req.Method, path, u.RawQuery, req.BodySHA256)
	return stepOp{text: text, approval: approval, uncoverable: c.BodyField(req.Method, path) != ""}, nil
}

// queryOp is the gateway's operation of the db_query text on r.
func queryOp(r inventory.Resource, text string) (dbproxy.Op, error) {
	switch r.Type {
	case postgres.TypeName, mysql.TypeName:
		db := ""
		if c, ok := r.Config.(databaseConfig); ok {
			db = c.GetDatabase()
		}
		return dbproxy.Op{DB: db, Text: text}, nil
	case connredis.TypeName:
		args, err := connredis.SplitArgs(text)
		return dbproxy.Op{DB: "0", Text: connredis.FormatArgs(connredis.MaskArgs(args))}, err
	case mongodb.TypeName:
		return mongoOp(text)
	case connes.TypeName:
		return esOp(text)
	}
	return dbproxy.Op{}, fmt.Errorf("resource type %q has no query text", r.Type)
}

// esOp is the operation of a request text as the gateway reads the request
// db_query sends: its escaped path and query, its body as
// connes.RequestText shows it. A body masked whole is not the request, so
// no step can cover it.
func esOp(text string) (dbproxy.Op, error) {
	method, uri, body, err := connes.SplitRequest(text)
	if err != nil {
		return dbproxy.Op{}, err
	}
	u, err := url.Parse("http://127.0.0.1" + uri)
	if err != nil {
		return dbproxy.Op{}, err
	}
	out, sealed := connes.RequestText(method, u.RequestURI(), []byte(body))
	if sealed {
		return dbproxy.Op{}, errSealed
	}
	return dbproxy.Op{Text: out}, nil
}

// errSealed is the error of a request body the gateway masks whole.
var errSealed = errors.New("elasticsearch: a body the gateway masks whole cannot be approved")

// mongoOp is the operation of a command text in its $db, as the gateway
// reads the message db_query builds from it.
func mongoOp(text string) (dbproxy.Op, error) {
	cmd, err := mongodb.ParseText(text)
	if err != nil {
		return dbproxy.Op{}, err
	}
	m, err := mongodb.ReadMessage(bytes.NewReader(mongodb.AppendMsg(nil, 0, 0, 0, cmd)))
	if err != nil {
		return dbproxy.Op{}, err
	}
	out, err := mongodb.CommandText(m)
	db, _ := cmd.Lookup("$db").StringValueOK()
	return dbproxy.Op{DB: db, Text: out}, err
}
