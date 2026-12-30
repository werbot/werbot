package tenancy

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// refused are the codes A may get for a request with B's ids.
var refused = []connect.Code{connect.CodeNotFound, connect.CodePermissionDenied, connect.CodeInvalidArgument, connect.CodeFailedPrecondition}

// broken are the codes of a control call with A's ids that never reached
// the method's work: the request or the id map is wrong, or the call failed
// before it proved anything (Internal, Unavailable).
var broken = []connect.Code{connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodePermissionDenied, connect.CodeUnimplemented,
	connect.CodeInternal, connect.CodeUnavailable}

// Auto is AutoWith of an empty request.
var Auto = AutoWith("")

// AutoWith checks a unary method with a request built from templateJSON (the
// protojson of its fields other than ids; "" none) and the ids of the id map:
// A's owner sends B's ids and gets a refused code or an answer without B's
// name and ids, and B's data stays unchanged; the same request with A's ids
// (the control) is not refused for its ids. A field set by the template keeps
// its value unless the id map has an id for it.
func AutoWith(templateJSON string) CaseFunc {
	return func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		t.Helper()
		require.NoError(t, autoErr(t, e, m, templateJSON, probe{caller: e.A, user: e.A.Owner, attack: e.BIDs, control: e.AIDs}))
	}
}

// probe is who calls in autoErr and with which ids: Auto's is A's owner
// with B's ids (attack), then with A's ids (control).
type probe struct {
	caller          werbottest.Tenant
	user            uuid.UUID
	attack, control map[string]uuid.UUID
	// as is the client of one call; nil: a new browser session of user.
	as func(t testing.TB) *http.Client
	// answer checks the body of each OK answer; nil: none.
	answer func(t testing.TB, body string)
}

// autoErr runs the check of AutoWith for p and returns what autoCheck found.
func autoErr(t testing.TB, e Env, m protoreflect.MethodDescriptor, templateJSON string, p probe) error {
	t.Helper()
	return check(t, e, m, p, request(t, m, templateJSON, p.attack), request(t, m, templateJSON, p.control))
}

// check sends attack, then control, as p's caller and returns what
// autoCheck found: the answers, and B's digest before the attack and after
// the control. Every case's calls go through it.
func check(t testing.TB, e Env, m protoreflect.MethodDescriptor, p probe, attack, control *dynamicpb.Message) error {
	t.Helper()
	before := Digest(t, e.Srv.Pool, e.B.ID)
	got := call(t, e.Srv, p, m, attack)
	ctl := call(t, e.Srv, p, m, control)
	for _, o := range []outcome{got, ctl} {
		if p.answer != nil && o.err == nil {
			p.answer(t, o.body)
		}
	}
	return autoCheck(got, ctl, before, Digest(t, e.Srv.Pool, e.B.ID), traceOf(e))
}

// outcome is the answer to a call: its error, else its protojson.
type outcome struct {
	err  error
	body string
}

// trace is what of B must not reach A: its name and its ids.
type trace struct {
	name string
	ids  []string
}

func traceOf(e Env) trace {
	b := trace{name: e.B.Name}
	for _, id := range append(e.B.IDs(), slices.Collect(maps.Values(e.BIDs))...) {
		b.ids = append(b.ids, id.String())
	}
	return b
}

// autoCheck decides Auto: attack is the answer with B's ids, control the
// answer with A's ids, before and after B's digest around both calls.
func autoCheck(attack, control outcome, before, after map[string]string, b trace) error {
	return errors.Join(attackErr(attack, b), Changed(before, after), controlErr(control))
}

func attackErr(o outcome, b trace) error {
	switch {
	case o.err != nil && !slices.Contains(refused, connect.CodeOf(o.err)):
		return fmt.Errorf("tenancy: with B's ids: %w", o.err)
	case o.err != nil && strings.Contains(o.err.Error(), b.name):
		return fmt.Errorf("tenancy: the error with B's ids names B: %w", o.err)
	case o.err != nil:
		return nil
	}
	for _, s := range append([]string{b.name}, b.ids...) {
		if strings.Contains(o.body, s) {
			return fmt.Errorf("tenancy: the answer with B's ids carries B's %s: %s", s, o.body)
		}
	}
	return nil
}

// Changed names the tables whose digest differs between before and after
// (Digest maps), or returns nil when none does.
func Changed(before, after map[string]string) error {
	var diff []string
	for k := range maps.Keys(before) {
		if v, ok := after[k]; !ok || v != before[k] {
			diff = append(diff, k)
		}
	}
	for k := range maps.Keys(after) {
		if _, ok := before[k]; !ok {
			diff = append(diff, k)
		}
	}
	if len(diff) == 0 {
		return nil
	}
	slices.Sort(diff)
	return fmt.Errorf("tenancy: B's data changed in %s", strings.Join(diff, ", "))
}

func controlErr(o outcome) error {
	if o.err != nil && slices.Contains(broken, connect.CodeOf(o.err)) {
		return fmt.Errorf("tenancy: control with A's ids: %w", o.err)
	}
	return nil
}

// request is the input of m from templateJSON with the ids of ids.
func request(t testing.TB, m protoreflect.MethodDescriptor, templateJSON string, ids map[string]uuid.UUID) *dynamicpb.Message {
	t.Helper()
	msg := dynamicpb.NewMessage(m.Input())
	if templateJSON != "" {
		require.NoError(t, protojson.Unmarshal([]byte(templateJSON), msg), "tenancy: template of %s", procedure(m))
	}
	require.NoError(t, fill(msg, m, ids, true))
	return msg
}

// fill sets the id fields of msg and, at the top level, of its nested
// messages. An id field of a oneof is set only when the template chose it.
func fill(msg protoreflect.Message, m protoreflect.MethodDescriptor, ids map[string]uuid.UUID, top bool) error {
	fs := msg.Descriptor().Fields()
	for i := range fs.Len() {
		f := fs.Get(i)
		if isID(f) && (msg.Has(f) || !inOneof(f)) {
			if err := setID(msg, f, m, ids); err != nil {
				return err
			}
			continue
		}
		for _, sub := range nested(msg, f, top) {
			if err := fill(sub, m, ids, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func setID(msg protoreflect.Message, f protoreflect.FieldDescriptor, m protoreflect.MethodDescriptor, ids map[string]uuid.UUID) error {
	id, ok := lookup(ids, m, strings.TrimSuffix(string(f.Name()), "s"))
	switch {
	case ok && f.IsList():
		msg.Clear(f)
		msg.Mutable(f).List().Append(protoreflect.ValueOfString(id.String()))
	case ok:
		msg.Set(f, protoreflect.ValueOfString(id.String()))
	case !msg.Has(f):
		return fmt.Errorf("tenancy: no id for %s field %s", procedure(m), f.FullName())
	}
	return nil
}

func inOneof(f protoreflect.FieldDescriptor) bool {
	o := f.ContainingOneof()
	return o != nil && !o.IsSynthetic()
}

// nested are the messages of field f of msg (top: a field of the request)
// whose ids fill sets: the messages the template put in the list f, or the
// message f with an id field of its own, in a oneof only when the template
// chose it.
func nested(msg protoreflect.Message, f protoreflect.FieldDescriptor, top bool) []protoreflect.Message {
	switch {
	case !top || f.Kind() != protoreflect.MessageKind || f.IsMap():
		return nil
	case f.IsList():
		return elems(msg, f)
	case (!inOneof(f) || msg.Has(f)) && holdsID(f.Message()):
		return []protoreflect.Message{msg.Mutable(f).Message()}
	}
	return nil
}

// elems are the messages of the list field f of msg.
func elems(msg protoreflect.Message, f protoreflect.FieldDescriptor) []protoreflect.Message {
	if !msg.Has(f) {
		return nil
	}
	l := msg.Mutable(f).List()
	out := make([]protoreflect.Message, l.Len())
	for i := range out {
		out[i] = l.Get(i).Message()
	}
	return out
}

// holdsID reports whether md has an id field outside a oneof.
func holdsID(md protoreflect.MessageDescriptor) bool {
	fs := md.Fields()
	for i := range fs.Len() {
		if isID(fs.Get(i)) && !inOneof(fs.Get(i)) {
			return true
		}
	}
	return false
}

// call sends req to m as p's caller (p.as, else a new browser session).
func call(t testing.TB, srv *werbottest.Server, p probe, m protoreflect.MethodDescriptor, req *dynamicpb.Message) outcome {
	t.Helper()
	var hc *http.Client
	if p.as != nil {
		hc = p.as(t)
	} else {
		hc = srv.ClientAs(t, p.caller, p.user)
	}
	c := connect.NewClient[dynamicpb.Message, dynamicpb.Message](hc, srv.URL+procedure(m),
		connect.WithSchema(m), connect.WithResponseInitializer(output))
	res, err := c.CallUnary(t.Context(), connect.NewRequest(req))
	if err != nil {
		return outcome{err: err}
	}
	body, err := protojson.Marshal(res.Msg)
	require.NoError(t, err)
	return outcome{body: string(body)}
}

// output makes the response message of the method in spec.
func output(spec connect.Spec, msg any) error {
	m, ok := spec.Schema.(protoreflect.MethodDescriptor)
	res, isDynamic := msg.(*dynamicpb.Message)
	if !ok || !isDynamic {
		return fmt.Errorf("tenancy: no method schema for %s", spec.Procedure)
	}
	*res = *dynamicpb.NewMessage(m.Output())
	return nil
}
