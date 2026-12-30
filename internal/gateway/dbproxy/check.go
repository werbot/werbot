package dbproxy

import (
	"context"
	"crypto/sha256"
	"strconv"
	"time"

	"github.com/werbot/werbot/internal/gateway"
)

// Bounds of the per-session state of a Guard.
const (
	decisionCacheSize = 1024
	decisionTTL       = 60 * time.Second // time-bound rules (hour, weekday, mfa_age) are seen within it
	maxStatements     = 10000            // the connector keeps at most as many live statements
	// approvalReuse is how long an approval of a statement covers its
	// executes: as long as the access store reuses one (access.AgentApprovalReuse).
	approvalReuse = 10 * time.Minute
)

// state is what Check and Approve keep for one session, under Guard.checkMu.
type state struct {
	version   string // of the PDP snapshot the caches belong to
	profile   gateway.QueryProfile
	decisions map[decisionKey]cachedDecision
	stmts     map[string]*statement
	queries   int    // operations of an agent counted toward MaxQueries
	hashBuf   []byte // of sum
}

type decisionKey struct{ classes, db string }

type cachedDecision struct {
	d  gateway.Decision
	at time.Time
}

// statement is a prepared statement: the SHA-256 of its text, its
// classification once known, and the SHA-256 of its last approved text with
// the time of that approval.
type statement struct {
	sha, approved [32]byte
	approvedAt    time.Time
	c             *classified
}

func (s *state) start(g *Guard) {
	s.decisions, s.stmts = map[decisionKey]cachedDecision{}, map[string]*statement{}
	if g.h.PDP != nil {
		s.version, s.profile = g.h.PDP.Version(), g.h.PDP.QueryProfile(g.probe())
	}
}

// probe is the query request the profile is asked for.
func (g *Guard) probe() gateway.AccessRequest {
	return gateway.AccessRequest{Action: g.action, Kind: gateway.KindStream}
}

// check is the Verdict of op; denied reports a deny that Check must record. A
// text can wait for its class: the end of the session, the rules and the age of
// what was decided before are read after that.
func (g *Guard) check(ctx context.Context, op Op) (v Verdict, denied bool) {
	if g.h.PDP == nil {
		return Verdict{Allow: true}, false
	}
	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	if g.overLimit(op.Kind) {
		return Verdict{Message: "query limit " + strconv.Itoa(g.h.Limits.MaxQueries) + " reached"}, false
	}
	g.refresh()
	var st *statement
	if op.Kind == "parse" {
		st = g.parsed(op)
	}
	if g.unruled() && op.Kind != "file" { // a path rule may deny a file op
		return Verdict{Allow: true}, false
	}
	c := g.operation(ctx, op, st)
	if c == unclassified || ctx.Err() != nil { // the session ended first: the text does not run
		return Verdict{Classes: c.classes, Message: "the session ended"}, false
	}
	g.refresh()
	return verdict(c, g.decide(op, c, time.Now()))
}

// unruled reports a person whose policy has no rule for the operations.
func (g *Guard) unruled() bool { return g.h.Limits == nil && !g.profile.Rules }

// overLimit counts an agent's query, execute and request and reports one past MaxQueries.
func (g *Guard) overLimit(kind string) bool {
	if g.h.Limits == nil || (kind != "query" && kind != "execute" && kind != "request") {
		return false
	}
	g.queries++
	return g.queries > g.h.Limits.MaxQueries
}

// refresh drops the decisions and the profile of an older snapshot.
func (g *Guard) refresh() {
	if v := g.h.PDP.Version(); v != g.version {
		g.version, g.profile = v, g.h.PDP.QueryProfile(g.probe())
		clear(g.decisions)
	}
}

// parsed keeps a new prepared statement. A Parse to a non-empty name it
// keeps never replaces it: the database refuses that Parse (42P05) and keeps
// the first statement; its text is judged on a statement of its own. The
// unnamed statement is replaced, as the database does. An Opaque Parse (the
// session lexes texts unlike the classifier) keeps its statement opaque at
// every execute: the database prepared the text under that lexing.
// ponytail: past maxStatements an arbitrary statement is forgotten (its
// executes become opaque); the connector bounds the live ones.
func (g *Guard) parsed(op Op) *statement {
	st := &statement{sha: g.sha(op)}
	if op.Opaque {
		st.c = opaque
	}
	if _, ok := g.stmts[op.Statement]; ok && op.Statement != "" {
		return st
	} else if !ok && len(g.stmts) >= maxStatements {
		for name := range g.stmts {
			delete(g.stmts, name)
			break
		}
	}
	g.stmts[op.Statement] = st
	return st
}

// Forget drops the prepared statement name: the connector closed it, the
// database refused its Parse, or SQL PREPARE, DEALLOCATE or DISCARD changed
// the statements. Its executes are opaque until a new Parse of the name.
func (g *Guard) Forget(name string) {
	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	delete(g.stmts, name)
}

// operation classifies op. An Opaque op is [opaque]; a tool call and a file op
// have the classes the connector gave it.
func (g *Guard) operation(ctx context.Context, op Op, parsed *statement) *classified {
	if op.Opaque {
		return opaque
	}
	switch op.Kind {
	case "query", "request":
		return g.classify(ctx, op.Text, g.sha(op), op.DB)
	case "parse":
		return parsed.remember(g.classify(ctx, op.Text, parsed.sha, op.DB))
	case "execute":
		st := g.stmts[op.Statement]
		if st == nil {
			return opaque
		}
		return g.executed(ctx, st, op)
	case "tool_call", "file":
		return toolClassified(op.Classes)
	}
	return opaque // a function call, or a kind that carries no text to classify
}

// granted reports an execute that an approval of its statement, granted less
// than approvalReuse before now, covers: exactly its text and parameters. An
// Opaque op is never granted.
func (g *Guard) granted(op Op, now time.Time) bool {
	if op.Kind != "execute" || op.Opaque {
		return false
	}
	st := g.stmts[op.Statement]
	return st != nil && now.Sub(st.approvedAt) < approvalReuse && st.approved == sha256.Sum256([]byte(ApprovalText(op)))
}

// executed is the classification of an execute of st: its text must be the
// parsed one (a cut text is opaque).
func (g *Guard) executed(ctx context.Context, st *statement, op Op) *classified {
	if st.c != nil {
		return st.c
	}
	if g.sum(op.Text) != st.sha {
		return opaque
	}
	return st.remember(g.classify(ctx, op.Text, st.sha, op.DB))
}

// remember keeps a deterministic classification of st and returns c.
func (st *statement) remember(c *classified) *classified {
	if !c.res.Transient {
		st.c = c
	}
	return c
}

// sha is op.SHA256, else the SHA-256 of op.Text.
func (g *Guard) sha(op Op) [32]byte {
	if op.SHA256 != ([32]byte{}) {
		return op.SHA256
	}
	return g.sum(op.Text)
}

// hashBufMax is the longest text sum hashes through the Guard's buffer.
const hashBufMax = 64 << 10

// sum is the SHA-256 of s; up to hashBufMax it copies s into a buffer it
// keeps, so a repeated text does not allocate.
func (g *Guard) sum(s string) [32]byte {
	if len(s) > hashBufMax {
		return sha256.Sum256([]byte(s))
	}
	g.hashBuf = append(g.hashBuf[:0], s...)
	return sha256.Sum256(g.hashBuf)
}

// decide asks the PDP about the operation, through the decision cache unless
// the profile is text dependent (a custom policy may apply to the guard's
// action), the classes are transient, an approval is granted, the op has
// Fields or it is a file op (its decision depends on them or on its paths).
// ponytail: a file op is decided every time; a cache keyed by classes, path
// hits, path outside and sftp_op if profiles show the load.
func (g *Guard) decide(op Op, c *classified, now time.Time) gateway.Decision {
	granted := g.granted(op, now)
	cached := !granted && op.Kind != "file" && op.Fields == nil && !g.profile.TextDependent && !c.res.Transient
	k := decisionKey{c.key, op.DB}
	if e, ok := g.decisions[k]; cached && ok && now.Sub(e.at) < decisionTTL {
		return e.d
	}
	d := g.h.PDP.Decide(g.request(op, c.classes, c.tables, c.writes, granted))
	if cached {
		if len(g.decisions) >= decisionCacheSize {
			clear(g.decisions) // ponytail: map instead of an LRU; an LRU if misses show
		}
		g.decisions[k] = cachedDecision{d: d, at: now}
	}
	return d
}

// request is the access request of op with classes and tables; a tool call
// carries its tool and arguments, a file op its operation and paths.
func (g *Guard) request(op Op, classes, tables, writes []string, granted bool) gateway.AccessRequest {
	r := gateway.AccessRequest{Action: g.action, Kind: gateway.KindStream, Command: op.Text, Classes: classes,
		Tables: tables, WriteTables: writes, DBName: op.DB, ApprovalGranted: granted,
		SFTPOp: op.SFTPOp, Paths: op.Paths, PathHits: op.PathHits, PathOutside: op.PathOutside,
		Query: op.Fields}
	if op.Kind == "tool_call" {
		r.Tool, r.Args = op.Text, op.Args
	}
	return r
}

// verdict is the Verdict of decision d of an operation of c; denied is a
// deny that no approval lifts.
func verdict(c *classified, d gateway.Decision) (v Verdict, denied bool) {
	v = Verdict{Allow: d.Allow, Classes: c.classes, Tables: c.tables, WriteTables: c.writes, PolicyIDs: d.Reasons}
	switch {
	case d.Allow:
	case len(d.Obligations) == 1 && d.Obligations[0] == gateway.ObligationApproval:
		v.Obligations, v.Message = d.Obligations, d.Message
	default:
		v.Message = denyMessage(d.Message, c.classes)
		denied = true
	}
	return v, denied
}

// denyMessage is the @message of a deny, else "not allowed (<classes>)".
func denyMessage(message string, classes []string) string {
	if message != "" {
		return message
	}
	return NotAllowed(classes)
}

func (g *Guard) denied(text string, classes, reasons []string) {
	if g.h.RecordDenial != nil {
		g.h.RecordDenial(gateway.ApprovalInput{Command: text, Classes: classes, Reasons: reasons})
	}
}
