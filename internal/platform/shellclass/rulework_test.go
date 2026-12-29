package shellclass

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// dearRules are n rules of 250 bytes that no word matches and that every byte
// of the word at their last field is compared with; head are the fields before.
func dearRules(n int, head string) []Override {
	out := make([]Override, n)
	for i := range out {
		out[i] = Override{fmt.Sprintf("%s*%s%03d", head, strings.Repeat("a", 246), i), []Class{Write}}
	}
	return out
}

// Input class "a command dear to match with the class rules": as before while
// the work is at most maxRuleWork. Above it the command keeps its classes and
// paths, has those of every rule too and is opaque with an unknown path.
func TestRuleWorkBound(t *testing.T) {
	const n = 400
	c := mustNew(t, append(dearRules(n, ""), Override{"b*", []Class{Read}}, Override{"rm", []Class{Read}})...)
	// the words "rm" (3 with the end, 2 more rules) and the long one (1 more rule)
	const rest, each = n*250*3 + 2*3 + 2*3, n*250 + 2
	const long = (maxRuleWork-rest)/each - 1
	command := func(long int) string { return "rm -rf /data; " + strings.Repeat("b", long) }

	a := c.Analyze(command(long), corpusHost, "~")
	if join(a.Classes) != "read" || a.Unresolved || len(a.Paths) != 1 {
		t.Fatalf("at the bound: got %+v, want read and /data", a)
	}
	paths := a.Paths
	if a = c.Analyze(command(long+1), corpusHost, "~"); join(a.Classes) != "opaque,read,write" || !a.Unresolved || !slices.Equal(a.Paths, paths) {
		t.Fatalf("above: got %+v, want opaque,read,write and %v", a, paths)
	}
	// in a container the rules are asked again for a program of no known role
	const placeless = (maxRuleWork-rest)/(2*each) - 1
	rules := CompilePaths([]PathRule{{ID: "etc", Globs: []string{"/etc/**"}, Access: AccessWrite, Effect: EffectDeny}})
	if a, hits, _ := c.AnalyzePlaceless(command(placeless), rules); join(a.Classes) != "read" || len(hits) != 0 {
		t.Fatalf("placeless at the bound: got %+v, hits %v", a, hits)
	}
	if a, hits, _ := c.AnalyzePlaceless(command(placeless+1), rules); join(a.Classes) != "opaque,read,write" || !a.Unresolved || len(hits) != 1 {
		t.Fatalf("placeless above: got %+v, hits %v", a, hits)
	}
	if got := c.Classify("rm -rf /data", ""); join(got) != "read" {
		t.Fatalf("the next command: got %v, every command has its own work", got)
	}
}

// Padding a command until its work is over the bound takes no class or path
// from it, wherever it stands: not one of the built-in table, and not one that
// only a class rule gives.
func TestRuleWorkNeverLowersACommand(t *testing.T) {
	c := mustNew(t, append(dearRules(400, ""), Override{"wipe-all", []Class{Destructive}})...)
	pad := strings.Repeat("b", maxRuleWork/(400*250))
	for _, cmd := range []string{"rm -rf /data; " + pad, pad + "; rm -rf /data", pad + "; wipe-all"} {
		a := c.Analyze(cmd, corpusHost, "~")
		if !slices.Contains(a.Classes, Destructive) || !slices.Contains(a.Classes, Opaque) || !a.Unresolved {
			t.Errorf("%.20s…: got %v, unresolved %v", cmd, a.Classes, a.Unresolved)
		}
		if strings.Contains(cmd, "/data") && len(a.Paths) != 1 {
			t.Errorf("%.20s…: got paths %v, want /data", cmd, a.Paths)
		}
	}
}

// Commands analyzed at once share no allowance (-race).
func TestRuleWorkOfCommandsAtOnce(t *testing.T) {
	c := mustNew(t, dearRules(500, "")...)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if got := c.Classify("ls "+strings.Repeat("b", 100), ""); join(got) != "read" {
				t.Errorf("got %v, want read", got)
			}
		})
	}
	wg.Wait()
}

// Input class "a text that is read again by every shell in it" counts every time.
func TestRuleWorkCountsNestedShells(t *testing.T) {
	const n = 400
	c := mustNew(t, dearRules(n, "* * ")...)
	text := "ls " + strings.Repeat("b", maxRuleWork/(n*250)/3)
	for depth, want := range map[int]string{1: "read", 2: "read", 4: "opaque,read,write"} {
		cmd := text
		for range depth {
			cmd = "bash -c " + quote(cmd)
		}
		if got := c.Classify(cmd, ""); join(got) != want {
			t.Errorf("%d shells: got %s, want %s", depth, join(got), want)
		}
	}
}

// Usual rules of about 30 bytes are matched with the text that has the most
// commands: 500 with 4 KiB, 10 with 64 KiB.
func TestUsualRulesStayBelowTheBound(t *testing.T) {
	for n, size := range map[int]int{500: 4 << 10, 10: 64 << 10} {
		rules := []Override{{"a", []Class{Read}}}
		for i := range n - 1 {
			rules = append(rules, Override{fmt.Sprintf("/opt/tools/bin/deploy-%03d-*.sh", i), []Class{Write}})
		}
		if got := mustNew(t, rules...).Classify(strings.Repeat("a;", size/2), ""); join(got) != "read" {
			t.Errorf("%d rules, %d bytes: got %s, want read", n, size, join(got))
		}
	}
}
