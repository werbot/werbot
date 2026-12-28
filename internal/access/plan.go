package access

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Plan limits.
const (
	PlanMaxSteps     = 50
	PlanMaxText      = 65536  // bytes of one step as sent
	PlanMaxQueryText = 16384  // bytes of the approval text of a query or request step: the gateway approves no longer one
	PlanMaxPath      = 8192   // bytes of the path and query of a request step
	PlanMaxTotal     = 262144 // bytes of all steps as sent
	PlanDefaultTTL   = time.Hour
	PlanMinTTL       = time.Minute
	PlanMaxTTL       = time.Hour
)

// Step decisions: what the policy said of a step when the plan was proposed.
const (
	DecisionAllow    = "allow"
	DecisionApproval = "approval"
	DecisionDeny     = "deny"
)

// PlanStepInput is one step of a plan: Text, a command or a query on a
// database resource, or Request, a request to a resource that takes them.
type PlanStepInput struct {
	Resource, Text string
	Request        *PlanRequest
}

// PlanRequest is an HTTP request as a plan step. Path is its target with the
// query; BodySHA256 is the lower-case hex SHA-256 of its body, "" without one.
type PlanRequest struct{ Method, Path, BodySHA256 string }

var (
	requestMethod = regexp.MustCompile(`^[A-Z]{1,16}$`)
	requestBody   = regexp.MustCompile(`^([0-9a-f]{64})?$`)
)

// PlanInput is a plan of an agent run; TTL 0 is PlanDefaultTTL.
type PlanInput struct {
	Reason string
	Steps  []PlanStepInput
	TTL    time.Duration
}

// PlanStep is one step of a plan as the policy evaluated it. Text is the
// gateway's approval text of the step and SHA256 its digest: a step covers a
// command, query or request whose approval has the same digest.
type PlanStep struct {
	Idx            int
	ResourceID     uuid.UUID
	Resource, Text string
	SHA256         []byte
	Classes        []string
	Decision       string // DecisionAllow | DecisionApproval | DecisionDeny
}

// StepEval is what the policy says of a step now: its approval text (a
// command as given, a query or request in the gateway's canonical form),
// classes and decision.
type StepEval struct {
	Text     string
	Classes  []string
	Decision string
}

// PlanEvaluator evaluates a step of a plan of p on resourceID as the gateway
// would. A resource p cannot reach is apperr.ErrNotFound: the plan then
// refuses it as an unknown name, telling nothing about it.
type PlanEvaluator interface {
	EvaluateStep(ctx context.Context, p principal.Principal, resourceID uuid.UUID, text string) (StepEval, error)
	// EvaluateRequest is EvaluateStep of a request; a resource whose type has
	// no request steps is apperr.ErrInvalidArgument.
	EvaluateRequest(ctx context.Context, p principal.Principal, resourceID uuid.UUID, r PlanRequest) (StepEval, error)
}

// ProposePlan asks one approval for the steps of p's agent run. Every step is
// evaluated; with no step that needs an approval nothing is stored and the ID
// is uuid.Nil. Otherwise the plan is a pending approval of kind plan that
// only someone who may approve every step may decide. Approved, it covers the
// steps that needed an approval for its run until it expires; denied steps
// stay denied.
func (s *Service) ProposePlan(ctx context.Context, p principal.Principal, in PlanInput) (Approval, error) {
	if p.AgentID == nil || p.RunID == nil {
		return Approval{}, denied("only an agent run proposes a plan")
	}
	if s.cfg.Plans == nil {
		return Approval{}, fmt.Errorf("plans are not configured: %w", apperr.ErrUnavailable)
	}
	reason, ttl, err := in.validate()
	if err != nil {
		return Approval{}, err
	}
	runEnd, res, err := s.planTargets(ctx, p, in.Steps)
	if err != nil {
		return Approval{}, err
	}
	if err := s.limitAsks(ctx, askKey(p.OrgID, p.UserID), AsksPerMinute); err != nil { // before the steps: their texts cost time and memory
		return Approval{}, err
	}
	steps, err := s.evaluateSteps(ctx, p, in.Steps, res)
	if err != nil {
		return Approval{}, err
	}
	if !slices.ContainsFunc(steps, func(st PlanStep) bool { return st.Decision == DecisionApproval }) {
		return Approval{Steps: steps}, nil
	}
	return s.newPlan(ctx, Approval{OrgID: p.OrgID, RequesterID: p.UserID, Kind: KindPlan, AgentRunID: p.RunID, Duration: ttl,
		Reason: reason, Steps: steps}, runEnd)
}

// newPlan stores plan a, pending until at most runEnd, after the policy
// context providers saw it.
func (s *Service) newPlan(ctx context.Context, a Approval, runEnd time.Time) (Approval, error) {
	set, err := s.settings.AccessSettings(ctx, a.OrgID)
	if err != nil {
		return Approval{}, err
	}
	stamp(&a)
	if _, err := s.contextFor(ctx, &a); err != nil {
		return Approval{}, err
	}
	err = s.tx(ctx, a.OrgID, a.RequesterID, func(st *dbq.Queries, tx pgx.Tx) error {
		return s.createPlan(ctx, st, tx, &a, min(set.RequestPendingTTL, time.Until(runEnd)))
	})
	if err != nil {
		return Approval{}, err
	}
	return a, nil
}

// validate checks the sizes of in and returns its reason and ttl.
func (in PlanInput) validate() (string, time.Duration, error) {
	if len(in.Steps) == 0 || len(in.Steps) > PlanMaxSteps {
		return "", 0, invalid("a plan has 1 to %d steps", PlanMaxSteps)
	}
	total := 0
	for _, st := range in.Steps {
		size, err := st.validate()
		if err != nil {
			return "", 0, err
		}
		total += size
	}
	if total > PlanMaxTotal {
		return "", 0, invalid("plan steps exceed %d bytes", PlanMaxTotal)
	}
	ttl := cmp.Or(in.TTL, PlanDefaultTTL)
	if ttl < PlanMinTTL || ttl > PlanMaxTTL {
		return "", 0, invalid("ttl must be %s to %s", formatDuration(PlanMinTTL), formatDuration(PlanMaxTTL))
	}
	reason, err := text("reason", in.Reason)
	return reason, ttl, err
}

// validate checks st and returns its size.
func (st PlanStepInput) validate() (int, error) {
	if (st.Text == "") == (st.Request == nil) {
		return 0, invalid("step needs exactly one of text or request")
	}
	if st.Request != nil {
		return len(st.Request.Path), st.Request.validate()
	}
	return len(st.Text), stepText(st.Text)
}

// validate refuses a request no gateway takes; the evaluator reads the path.
func (r PlanRequest) validate() error {
	switch {
	case !requestMethod.MatchString(r.Method) || r.Method == http.MethodConnect:
		return invalid("request method must be 1 to 16 upper-case letters and not CONNECT")
	case !strings.HasPrefix(r.Path, "/") || len(r.Path) > PlanMaxPath:
		return invalid("request path must start with / and have at most %d bytes", PlanMaxPath)
	case !requestBody.MatchString(r.BodySHA256):
		return invalid("body_sha256 must be 64 lower-case hex digits or empty")
	}
	return nil
}

// stepText refuses a text over PlanMaxText bytes or one the database cannot store.
func stepText(t string) error {
	switch {
	case len(t) > PlanMaxText:
		return invalid("a step has 1 to %d bytes", PlanMaxText)
	case !utf8.ValidString(t) || strings.ContainsRune(t, 0):
		return invalid("a step must be UTF-8 without NUL")
	}
	return nil
}

// planTargets returns the end of p's run, refused unless it runs, and the
// resources the steps name, by name.
func (s *Service) planTargets(ctx context.Context, p principal.Principal, steps []PlanStepInput) (time.Time, map[string]dbq.ResourcesByNameRow, error) {
	names := make([]string, len(steps))
	for i, st := range steps {
		names[i] = st.Resource
	}
	var run dbq.PlanRunRow
	byName := map[string]dbq.ResourcesByNameRow{}
	err := s.tx(ctx, p.OrgID, p.UserID, func(st *dbq.Queries, _ pgx.Tx) (err error) {
		run, err = st.PlanRun(ctx, dbq.PlanRunParams{ID: *p.RunID, OrgID: p.OrgID, AgentID: *p.AgentID})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !run.Live) {
			return failed("agent run is not active")
		}
		if err != nil {
			return err
		}
		rows, err := st.ResourcesByName(ctx, dbq.ResourcesByNameParams{OrgID: p.OrgID, Names: names})
		for _, r := range rows {
			byName[r.Name] = r
		}
		return err
	})
	return run.ExpiresAt, byName, err
}

// evaluateSteps evaluates every step on its resource; a name that is not a
// resource refuses the plan.
func (s *Service) evaluateSteps(ctx context.Context, p principal.Principal, in []PlanStepInput, res map[string]dbq.ResourcesByNameRow) ([]PlanStep, error) {
	for _, st := range in {
		if _, ok := res[st.Resource]; !ok {
			return nil, invalid("unknown resource %q", st.Resource)
		}
	}
	out := make([]PlanStep, len(in))
	for i, st := range in {
		r := res[st.Resource]
		ev, err := s.evaluateStep(ctx, p, r.ID, st)
		if errors.Is(err, apperr.ErrNotFound) {
			return nil, invalid("unknown resource %q", st.Resource)
		}
		if err != nil {
			return nil, err
		}
		if err := checkEval(ev, st.kind(r.Type)); err != nil {
			return nil, err
		}
		stepSHA := sha256.Sum256([]byte(ev.Text))
		out[i] = PlanStep{Idx: i, ResourceID: r.ID, Resource: r.Name, Text: ev.Text, SHA256: stepSHA[:],
			Classes: append([]string{}, ev.Classes...), Decision: ev.Decision}
	}
	return out, nil
}

// evaluateStep evaluates st on resource id.
func (s *Service) evaluateStep(ctx context.Context, p principal.Principal, id uuid.UUID, st PlanStepInput) (StepEval, error) {
	if st.Request != nil {
		return s.cfg.Plans.EvaluateRequest(ctx, p, id, *st.Request)
	}
	return s.cfg.Plans.EvaluateStep(ctx, p, id, st.Text)
}

// kind says what st is on a resource of type typ.
func (st PlanStepInput) kind(typ string) string {
	switch {
	case st.Request != nil:
		return "request"
	case runsQueries(typ):
		return "query"
	}
	return "command"
}

// checkEval refuses a query or request step the gateway could never approve and
// an evaluation without text or decision.
func checkEval(ev StepEval, kind string) error {
	switch {
	case kind != "command" && len(ev.Text) > PlanMaxQueryText:
		return invalid("%s step exceeds %d bytes of approval text", kind, PlanMaxQueryText)
	case ev.Text == "":
		return errors.New("access: plan step evaluated without text")
	case ev.Decision != DecisionAllow && ev.Decision != DecisionApproval && ev.Decision != DecisionDeny:
		return fmt.Errorf("access: plan step evaluated as %q", ev.Decision)
	}
	return nil
}
