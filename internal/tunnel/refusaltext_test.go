package tunnel

import (
	"reflect"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// Every free text of a heartbeat refusal reaches the store with U+FFFD in
// place of a NUL. Reason and classes are enumerations of the request.
func TestDenialHoldsNoNUL(t *testing.T) {
	in := &gatewayv1.Denial{KeyFingerprint: "k\x00", Resource: "r\x00", Kind: "e\x00", Target: "a\x00\x00b\n",
		Reason: "denied", Classes: []string{"read"}, Paths: []string{"/p", "/q\x00"}, Reasons: []string{"x\x00"}}
	got := denialOf(in)
	want := Denial{KeyFingerprint: "k\uFFFD", Resource: "r\uFFFD", Kind: "e\uFFFD", Target: "a\uFFFD\uFFFDb\n",
		Reason: "denied", Classes: []string{"read"}, Paths: []string{"/p", "/q\uFFFD"}, Reasons: []string{"x\uFFFD"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("denial %+v, want %+v", got, want)
	}
	if in.GetPaths()[1] != "/q\x00" {
		t.Fatal("the request was changed")
	}
}

// The same for the refusal of an agent; its command stays within the bytes
// the store takes.
func TestRecordDenialHoldsNoNUL(t *testing.T) {
	agents := &fakeAgents{}
	h, gctx, _ := handlerFor(Deps{Agents: agents})
	record := func(command string) AgentDenial {
		t.Helper()
		_, err := h.RecordDenial(gctx, connect.NewRequest(&gatewayv1.RecordDenialRequest{RunId: uuid.NewString(),
			Resource: "r\x00", Command: command, Classes: []string{"read"}, Reasons: []string{"x\x00"}}))
		if err != nil {
			t.Fatal(err)
		}
		return agents.denials[len(agents.denials)-1]
	}
	got := record("a\x00b")
	if got.Resource != "r\uFFFD" || got.Command != "a\uFFFDb" || !reflect.DeepEqual(got.Reasons, []string{"x\uFFFD"}) {
		t.Fatalf("agent denial %+v", got)
	}
	// 1024 bytes on the wire, three times as many once replaced
	long := record("cat " + strings.Repeat("\x00", 1020)).Command
	if want := "cat " + strings.Repeat("\uFFFD", 340); long != want {
		t.Fatalf("command of %d bytes, want %d", len(long), len(want))
	}
	// the 1024th byte would be the first of a 342nd U+FFFD
	border := record(strings.Repeat("\x00", 1024)).Command
	if want := strings.Repeat("\uFFFD", 341); border != want {
		t.Fatalf("command of %d bytes, want %d", len(border), len(want))
	}
}

// NUL alone is replaced; a text without one, and a nil list, stay as they are.
func TestStorableText(t *testing.T) {
	for in, want := range map[string]string{"": "", "ls -l\n\t\x01é": "ls -l\n\t\x01é", "\x00": "\uFFFD"} {
		if got := storable(in); got != want {
			t.Fatalf("storable(%q) = %q, want %q", in, got, want)
		}
	}
	if got := storableAll(nil); got != nil {
		t.Fatalf("storableAll(nil) = %v", got)
	}
}
