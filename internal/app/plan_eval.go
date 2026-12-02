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

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/connector"
	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/connector/mysql"
	"github.com/werbot/werbot/internal/connector/postgres"
	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
)

// planEvaluator decides the steps of a plan as the gateway would decide
// them for the agent of the principal (access.PlanEvaluator). s.Policy and
// s.Inventory are read at call time: newServices sets them after access.
type planEvaluator struct{ s *services }

// EvaluateStep is the policy's decision on text run on resourceID by p's
// agent from the caller's address now: allow, approval (the approval
// obligation) or deny, with the text the gateway would ask an
// approval for (planText). A resource the agent cannot reach is
// apperr.ErrNotFound: the plan then names it unknown.
func (e planEvaluator) EvaluateStep(ctx context.Context, p principal.Principal, resourceID uuid.UUID, text string) (access.StepEval, error) {
	if p.AgentID == nil {
		return access.StepEval{}, fmt.Errorf("plan step of a person: %w", apperr.ErrPermissionDenied)
	}
	ip, now := clientip.From(ctx), time.Now()
	reach, err := e.s.Policy.AgentResources(ctx, p.OrgID, *p.AgentID, ip, now)
	if err != nil {
		return access.StepEval{}, err
	}
	if _, ok := reach[resourceID]; !ok {
		return access.StepEval{}, fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	r, err := e.s.Inventory.Get(ctx, p.OrgID, resourceID)
	if err != nil {
		return access.StepEval{}, err
	}
	approval, err := planText(r, text)
	if err != nil {
		return access.StepEval{}, err
	}
	res, err := e.s.Policy.TestCommandAgent(ctx, p.OrgID, *p.AgentID, resourceID, text, "", ip, now)
	if err != nil {
		return access.StepEval{}, err
	}
	return stepEval(approval, res)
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
