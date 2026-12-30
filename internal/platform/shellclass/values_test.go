package shellclass

import (
	"slices"
	"strings"
	"testing"
)

// valueTexts have a place where bash calculates or expands a value once more,
// by the kind of the place.
var valueTexts = map[string][]string{
	"arithmetic in a word": {
		"echo $((x))", "echo $(($x + 1))", "echo $[x]", "echo $((a[1]))", "cat <<E\n$((x))\nE", "echo \"$((1 + $1))\"",
		"echo $(($(cat a)))", "echo $((-x))", "echo $(((x)))", "echo $((${?:+$x}))", "echo $((1 + x))", "echo $((x + 1))",
	},
	"index that is read": {
		"echo ${a[x]}", "echo ${a[$x]}", "echo ${#a[x]}", "echo \"${a[x]:-b}\"", "echo ${a['x']}", "cat <<E\n${a[$x]}\nE",
		"echo ${x:-${a[$x]}}",
	},
	"index that is written": {"a[x]=1; ls", "a[$x]+=1 ls", "a['x']=1", "a=([x]=1); ls", "a=([$x]=1)"},
	"offset and length":     {"echo ${s:x}", "echo ${s:$x}", "echo \"${s:0:x}\"", "echo ${@:x}", "echo ${a[@]:x:1}"},
	"value as a prompt":     {"echo ${x@P}", "echo \"${@@P}\"", "echo ${a[0]@P}"},
	"name in a value":       {"echo ${!x}", "echo \"${!x:-a}\"", "echo ${!1}", "echo ${!a[0]}", ": ${!x:=/b}"},
	"-v of test": {
		"test -v \"$x\"", "[ -v 'a[x]' ]", "[ -v a[$x] ]", "[ ! -v $x ]", "[ a -a -v \"$x\" ]", "command test -v 'a[x]'",
		"\\test '-v' 'a[x]'", "/usr/bin/[ -v $x ]", "if [ -v \"$x\" ]; then ls; fi",
	},
	"operator of test in a value": {
		"[ \"$x\" \"$y\" ]", "test $x $y", "[ $a $x $b ]", "[ \"$x\" 'a[x]' ]", "[ ! \"$x\" \"$y\" ]", "[ a = a -a \"$x\" \"$y\" ]",
		"[ {-v,\"$x\"} ]", "[ -{v,z} \"$x\" ]", "test -v{,} 'a[x]'", "[ $y{-v,\"$x\"} ]", "{test,-v,\"$x\"}", "[ -\"$x\" \"$y\" ]", "command [ \"$x\" \"$y\" ]", "[ a \"$x\" \"$y\" \"$z\" ]", "[ a \"$x\" \"$y\" 'a[x]' ]",
	},
	"name that a builtin gives a value": {
		"read 'a[x]' <<<b", "read -r a \"b[$x]\"", "read \"$x\"", "command read 'a[x]'", "printf -v 'a[x]' b", "printf -v \"$x\" b", "printf -v'a[x]' b", "printf {-v,\"$x\"} b", "printf \"-$y\" 'a[x]' b", "read RANDOM", "printf -v OPTIND %s \"$x\"", "printf -{v,z} 'a[x]' b", "unset {b,\"$x\"}",
		"unset 'a[x]'", "unset -v \"$x\"", "mapfile 'a[x]'", "readarray \"$x\"", "getopts a 'b[x]'", "wait -n -p 'a[x]'",
		"command let 'a=x'", "command declare 'a[x]=1'", "command export \"$x\"",
		"command typeset -i a=x", "command local 'a[x]=1'", "command readonly 'a[x]=1'",
	},
	"variable that is an integer": {
		"BASHPID+=$x; ls", "BASHPID[0]=$x", "RANDOM=$x; ls", "SECONDS=x ls", "OPTIND+=$x", "LINENO=$x", "HISTCMD='a'", "SRANDOM=$x", "for RANDOM in $x; do ls; done",
		": ${OPTIND:=$x}", "RANDOM=(a)",
	},
	"prompt of the trace": {
		"PS4=$x; ls", "PS4='a' bash -xc ls", "env PS4=a bash -xc ls", "env 'PS4=a' ls", "env P\\S4=$x ls", "for PS4 in $x; do ls; done",
		"env SHELLOPTS=xtrace PS4=$x bash -c ls",
	},
	"index in the name of a descriptor": {
		"echo {a[x]}>/dev/null", "ls {a['x']}</dev/null", "echo {a[$x]}\\\n>/dev/null", "echo {a\\\n['x']}>/dev/null", "echo {a['x']}\\\n</dev/null", "ls {a\\\n[x]}>/dev/null", "exec {a[x]}>&-",
		"{a[x]}>/dev/null ls",
	},
	"translated text": {"echo $\"a\"", "echo $\"a $x\""},
}

func TestValueThatIsEvaluatedIsOpaqueAndUnresolved(t *testing.T) {
	c := mustNew(t)
	check := func(kind, in string) {
		if got := c.Analyze(in, corpusHost, "/srv"); !got.Unresolved || !slices.Contains(got.Classes, Opaque) {
			t.Errorf("%s: %q: classes %v, unresolved %v, want opaque and unresolved", kind, in, got.Classes, got.Unresolved)
		}
	}
	for kind, texts := range valueTexts {
		for _, in := range texts {
			check(kind, in)
			check(kind+", nested", "bash -c "+quote(in))
		}
	}
}

// What is evaluated keeps the classes and paths found beside it.
func TestValueThatIsEvaluatedKeepsWhatWasFound(t *testing.T) {
	analyzeAll(t, "/srv", map[string]string{
		"echo ${a[x]} > b; cat c":     "? r:/srv/c w:/srv/b",
		"[ -v \"$x\" ] && touch b":    "? w:/srv/b",
		"echo $((x)); cat b":          "? r:/srv/b",
		"PS4=$x bash -xc 'cat b'":     "? r:/srv/b",
		"cat b {a[$x]}</dev/null":     "? r:/srv/b",
		"RANDOM=$x; cat b; ls $\"c\"": "? r:/srv/b",
	})
}

// Constants and forms that bash does not evaluate change nothing.
func TestConstantStaysAsItIs(t *testing.T) {
	c := mustNew(t)
	for _, in := range []string{
		"echo ${a[0]} ${a[@]} \"${a[*]}\" ${#a[@]} ${!a[@]} ${#a} ${a[$#]}", "echo ${!x*} ${!x@}",
		"echo ${s:0:7} ${s:$#} ${s:1}", "echo ${x@Q} ${x@U} ${x@A}", "echo ${x#$y} ${x/$y/$z} ${x:-$y} ${x^^}",
		"[ -v x ]", "[ -v a[1] ]", "test -v 'a[@]'", "[ \"$x\" = \"$y\" ]", "[ \"$x\" -eq 1 ]", "[ -n \"$x\" ]", "[ \"$x\" ]",
		"[ -n \"$x\" -a \"$y\" = b ]", "[ \"$x\" = -v ]", "[ ! \"$x\" ]", "[ \"$x\" -a \"$y\" ]", "test \"$x\" = a -o \"$y\" = \"$z\"",
		"[ \"$x\" x ]", "[ $x = y ]", "SECONDS=0; ls", "RANDOM=$$; ls", "OPTIND=1 ls", "SECONDS=\"0\"; ls", "grep PS4 /srv/a", "grep PATH /srv/a",
		"[ a{,b} = c ]", "[ -f *.log ]", "[ '{a}' = \"$x\" ]", "[ -f \"$x\"/*.log ]", "printf 'a[x]' b",
		"echo {a[x]} >/dev/null", "echo '{a[x]}'>/dev/null", "echo {a['x']}b>/dev/null", "echo {a['x']} b>/dev/null", "echo {a,b}>/dev/null", "ls {fd}>/dev/null", "echo \"a\"",
		"for x in $y; do ls; done",
	} {
		got := c.Analyze(in, corpusHost, "/srv")
		if got.Unresolved || slices.Contains(got.Classes, Opaque) {
			t.Errorf("%q: classes %v, unresolved %v, want neither opaque nor unresolved", in, got.Classes, got.Unresolved)
		}
	}
	for _, in := range []string{"echo $((1 + 2 * 3))", "echo $((0xff - 16#a))", "echo $(($# + ${#x} + $? + $$ + $!))", "echo $((-1))", "echo $(((1) + 2))", "a[0]=1; ls", "echo $[1]",
		"read a b", "read 'a[0]'", "unset 'a[1]' b", "printf -v a \"$x\"", "printf -v 'a[@]' b", "printf '%s[x]' \"$x\"", "getopts ab a", "unset -v a", "printf \"$y\" 'a[x]'"} {
		if got := c.Analyze(in, corpusHost, "/srv"); got.Unresolved {
			t.Errorf("%q is unresolved, want no unknown path", in)
		}
	}
}

// A variable that decides which program runs is seen whatever gives it a value.
func TestHijackVariableInEveryForm(t *testing.T) {
	c := mustNew(t)
	for _, name := range strings.Fields("PATH LD_PRELOAD LD_AUDIT LD_LIBRARY_PATH BASH_ENV ENV IFS BASH_CMDS BASH_ALIASES") {
		for _, in := range []string{
			name + "=/a; ls", name + "+=/a ls", name + "[0]=/a; ls", "for " + name + " in /a; do ls; done",
			"select " + name + " in /a; do ls; done", "ls {" + name + "}>/dev/null", "ls {" + name + "[0]}>/dev/null", ": ${" + name + ":=/a}", ": ${" + name + "=/a}",
			"env " + name + "=/a ls", "env '" + name + "=/a' ls", "read " + name, "printf -v " + name + " /a", "export " + name + "=/a",
			name + "=([ls]=/a); ls",
		} {
			if got := c.Analyze(in, corpusHost, "/srv"); !slices.Contains(got.Classes, Opaque) {
				t.Errorf("%q: classes %v, want opaque", in, got.Classes)
			}
		}
	}
	for _, in := range []string{"echo $PATH ${PATH:-a}", "for x in PATH; do ls; done", "ls 2>/dev/null"} {
		if got := c.Analyze(in, corpusHost, "/srv"); slices.Contains(got.Classes, Opaque) {
			t.Errorf("%q: classes %v, want no opaque", in, got.Classes)
		}
	}
}

// A changed HOME or CDPATH leaves "~" and relative paths unknown, whatever gives it a value.
func TestHomeVariableInEveryForm(t *testing.T) {
	c := mustNew(t)
	for _, name := range []string{"HOME", "CDPATH"} {
		for _, in := range []string{
			"for " + name + " in /etc; do cat ~/a; done", "for " + name + " in /etc; do true; done; cat ~/a",
			"select " + name + " in /etc; do cat ~/a; done", "cat ~/a {" + name + "}</dev/null", name + "=/etc; cat ~/a",
			": ${" + name + ":=/etc}; cat ~/a", "env " + name + "=/etc bash -c 'cat ~/a'", "env '" + name + "=/etc' bash -c 'cat ~/a'",
			"env \"" + name + "\"=/etc bash -c 'cat ~/a'", "env " + name[:1] + "\\" + name[1:] + "=/etc bash -c 'cat ~/a'",
		} {
			if got := c.Analyze(in, corpusHost, "~"); !got.Unresolved || len(got.Paths) != 0 && !slices.Contains(got.Classes, Opaque) {
				t.Errorf("%q: %s, want an unknown path", in, summary(got))
			}
		}
	}
}
