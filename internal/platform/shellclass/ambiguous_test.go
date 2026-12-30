package shellclass

import (
	"slices"
	"testing"
)

// ambiguousTexts are texts of which a shell and the parser may read other
// commands. Each one gets the classes and paths found and opaque with an
// unresolved path besides.
var ambiguousTexts = map[string]string{
	"touch /srv/x\r\n":                                              "? w:/srv/x",
	"touch /srv/x\r\ncat /srv/y\r\n":                                "? r:/srv/y w:/srv/x",
	"cat '/srv/x\r'; cat /srv/y":                                    "? r:/srv/y",
	"echo a \\\r\ntouch /srv/x":                                     "? r:/srv/x",
	"echo a\r# ; touch /srv/x":                                      "?",
	"sh -c 'echo a\r# ; touch /srv/x'":                              "?",
	"cat /srv/x\x00":                                                "? r:/srv/x",
	"cat /srv/y # c \\\ntouch /srv/x":                               "? r:/srv/touch r:/srv/x r:/srv/y",
	"sh -c 'echo a # c \\\ntouch /srv/x'":                           "? r:/srv/x",
	"sh -c \"echo a # c \\\\\ntouch /srv/x\"":                       "? r:/srv/x",
	"su -c 'echo a # c \\\ntouch /srv/x'":                           "? r:/srv/x",
	"echo $(echo a # c \\\ntouch /srv/x\n)":                         "? r:/srv/x",
	"echo `echo a # c \\\\\ntouch /srv/x\n`":                        "? r:/srv/x",
	"cat <<E\na\n\\\nE\ntouch /srv/x\nE":                            "?",
	"cat <<E\nE\\\n\ntouch /srv/x\nE":                               "?",
	"cat <<-E\na\n\t\\\n\tE\ntouch /srv/x\nE":                       "? w:/srv/x",
	"cat <<E\n${x:-\nE\ntouch /srv/x\n}\nE":                         "?",
	"echo `cat <<E\n\\\\`\ntouch /srv/x\nE\n`":                      "?",
	"echo \"$(cat <<E\nE)\"\ntouch /srv/x\nE\n)\"":                  "?",
	"echo $(cat <<E\nEb)\ntouch /srv/x\nE\n)":                       "?",
	"echo \"${x%$\x01${x}\"\ntouch /srv/x\"}\"":                     "?",
	"echo ${x%$\x01${x}}; cat /srv/y":                               "? r:/srv/y",
	"echo \"${x:-\"}\"; touch /srv/x; echo \"}\"":                   "?",
	"echo \"`x='`\"; touch /srv/x; echo \"`'`\"":                    "?",
	"echo `echo '`; touch /srv/x; echo `'`":                         "?",
	"echo $(echo $a#; touch /srv/x\n)":                              "?",
	"echo \"`echo $a# | touch /srv/x\n`\"":                          "?",
	"echo $(echo ${a}#; touch /srv/x\n)":                            "?",
	"echo \"${x#${x:${x}}\"; touch /srv/x; echo \"}\"":              "?",
	"echo ${x:-$\\\n${x:-}; touch /srv/x; echo }":                   "?",
	"echo $(:; x=\\\n<(<<'E')\ntouch /srv/x\nE\n)":                  "?",
	"cat <(cat <<E)\ntouch /srv/x\nE":                               "?",
	"cat <<E\n$\\\n(touch /srv/x)\nE":                               "?",
	"cat <<A\n$x\nA\ncat <<E\n$\\\n(touch /srv/x)\nE":               "?",
	"echo $\\\n{x:-'}; touch /srv/x; echo '}":                       "?",
	"cat <<\\\n-E\n\tE\ntouch /srv/x\n-E":                           "?",
	"cat <<E\n$(cat <<F\nF\n)\nE\ntouch /srv/x":                     "? w:/srv/x",
	"echo $(echo $a\\\n#; touch /srv/x\n)":                          "?",
	"echo `cat <<E\na\nE\n`":                                        "?",
	"cat <<EF\nE\\\nF\ntouch /srv/x\nEF":                            "?",
	"cat <<-E\n${x:-\n\tE\ntouch /srv/x\n}\nE":                      "?",
	"cat <<E\n\\\nE\ntouch /srv/x\nE":                               "?",
	"echo ${x:-<(touch /srv/x)}":                                    "?",
	"echo ${x:->(touch /srv/x)}":                                    "?",
	"echo \"$${\"'\"}\"; touch /srv/x; echo \"'":                    "?",
	"echo ${x:'}''; touch /srv/x; echo \\'}":                        "?",
	"cat <<E; echo \"${x:-'}\"; touch /srv/x; echo \"'}\"\n${y}\nE": "?",
	"echo `cat <<-E\na\nE\n`":                                       "?",
	"echo \"$$(\"'\")\"; touch /srv/x; echo \"'":                    "?",
	"echo ${x#${x:${x}}; touch /srv/x}":                             "?",
	"echo ${x:\\}; touch /srv/x}":                                   "?",
	"echo \"${x#\"; touch /srv/x; echo \"}\"":                       "?",
	"echo $(cat <<E)\ntouch /srv/x\nE":                              "?",
	"echo $(echo $(echo a) <<E)\ntouch /srv/x\nE":                   "?",
	"cat <<E\na\\\nE\ntouch /srv/x\nE":                              "?",
	"echo \"${x:-'}\"; touch /srv/x; echo \"'}\"":                   "?",
	"cat <<E\n${x:-'}\n$(touch /srv/x)\n'}\nE":                      "?",

	"echo ${x:->\\\n(touch /srv/x)}":       "?",
	"echo ${x:-<\\\n(touch /srv/x)}":       "?",
	"echo $${x:-'}; touch /srv/x; echo '}": "?",
	"cat <<E\n$${x:-\"'\"}\nE\ncat /srv/y": "? r:/srv/y",
	"cat <<E\n$$(date)\nE\ncat /srv/y":     "? r:/srv/y",

	// a line of a here-document that ends in the stop word, or is it once joined
	"cat <<E\n\\E\n: '\nE\ntouch /srv/x\n: '\nE":    "?",
	"cat <<EOF\nE\\\nOF\ntouch /srv/x\nEOF":         "?",
	"cat <<E\na \\\nb \\\nE\ntouch /srv/x\nE":       "?",
	"cat <<E\n${x}E\n: '\nE\ntouch /srv/x\n: '":     "?",
	"cat <<E\n$x\\\nE\n: '\nE\ntouch /srv/x\n: '":   "?",
	"cat <<E\n$?E\n: '\nE\ntouch /srv/x\n: '":       "?",
	"cat <<E\n$(:)E\n: '\nE\ntouch /srv/x\n: '":     "?",
	"cat <<E\n`:`E\n: '\nE\ntouch /srv/x\n: '":      "?",
	"cat <<E\n$$E\n: '\nE\ntouch /srv/x\n: '":       "?",
	"cat <<E\n$1E\n: '\nE\ntouch /srv/x\n: '":       "?",
	"cat <<-E\n\t$#E\n: '\nE\ntouch /srv/x\n: '":    "?",
	"cat <<-E\n\ta${x}E\n: '\nE\ntouch /srv/x\n: '": "?",

	"echo $(cat <<'EOF'\nE\\\nOF\ntouch /srv/x\nEOF\n)":  "?",
	"echo $(cat <<'EOF'\nEOF\\\n)\ntouch /srv/x\nEOF\n)": "?",
	"echo $(cat <<'EOF'\na\\\nEOF\ntouch /srv/x\nEOF\n)": "? w:/srv/x",
	"cat <<-EOF\n\tE\\\nOF\ntouch /srv/x\nEOF":           "?",

	// a stop word behind an escaped backslash, which joins nothing
	"cat <<E\nx\\\\\nE\\\n\ntouch /srv/x\nE":           "?",
	"cat <<E\nx\\\\\\\\\nE\\\n\ntouch /srv/x\nE":       "?",
	"cat <<-E\n\t\\\\\n\tE\\\n\ntouch /srv/x\nE":       "?",
	"echo $(cat <<E\nx\\\\\nE\\\n\ntouch /srv/x\nE\n)": "?",

	// an empty text behind the substitution that asks for it
	"echo $(cat <<'touch b')\ntouch b\n":             "?",
	"echo $(cat <<E; cat <<'touch b')\nE\ntouch b\n": "?",

	// a line in a substitution that begins with the stop word
	"echo $(cat <<E\nEb\n)\ntouch /srv/x\nE\n)":                "?",
	"echo $(cat <<'EOF'\na\nEOF b\nc\n)\ntouch /srv/x\nEOF\n)": "?",
	"echo $(cat <<'E'\na\\\nEb\n)\ntouch /srv/x\nE\n)":         "?",
	"echo \"$(cat <<-E\n\tEb\n)\"\ntouch /srv/x\nE\n)\"":       "?",

	// a here-document in a substitution in braces: a line that only contains the stop word
	"echo ${x:-$(cat <<E\na\n\tE\n)}\ntouch /srv/x\nE\n)}":        "?",
	"echo \"${x:-$(cat <<'E'\na\nxE\n)}\"\ntouch /srv/x\nE\n)}\"": "?",
	"a=${b[$(cat <<E\nxE\n)]}\ntouch /srv/x\nE\n)]}":              "?",
	"echo ${x#${y:+$(cat <<E\nxE\n)}}\ntouch /srv/x\nE\n)}}":      "?",
	"echo ${x:=$(cat <<-E\n\txE\n)}\ntouch /srv/x\nE\n)}":         "?",
	"echo ${x:-$(cat <<E\na\nE\n)}; cat b":                        "? r:/srv/b",

	// a line with a here-document that ends inside something it opens
	"cat <<E; case x in x) \n: '\nE\ntouch /srv/x\nesac #'\nesac\nE\n":   "?",
	"cat <<'E'; case x in x) \n: '\nE\ntouch /srv/x\nesac #'\nesac\nE\n": "?",
	"<<E;(\n: '\nE\ntouch /srv/x #'\n)\nE":                               "?",
	"<<E;time (\n: '\nE\ntouch /srv/x #'\n)\nE":                          "?",
	"<<E;! (\n: '\nE\ntouch /srv/x #'\n)\nE":                             "?",
	"<<\"E\";(\n: '\nE\ntouch /srv/x #'\n)\nE":                           "?",
	"cat <<A <<E;(\n: '\nA\nE\ntouch /srv/x #'\n)\nA\nE":                 "?",
	"cat <<E; (\nE\n:)\nE":                                               "?",
	"cat <<E | while read l; do\na\nE\n:; done":                          "?",
	"cat <<E; f()\n{ : '\nE\ntouch /srv/x #'\n}\nE":                      "?",
	"cat <<E; f()\na\nE\n{ :; }":                                         "?",
	"cat <<E; {\na\nE\n:; }":                                             "?",
	"cat <<E 'a\nb'\nc\nE":                                               "?",
	"cat <<E \\\n-n\nc\nE":                                               "?",

	// a stop word that is not plain
	"cat <<\"E\\\"F\"\nE\\\"F\n: '\nE\"F\ntouch /srv/x\n: '\n": "?",
	"cat <<\"E\\$F\"\nE\\$F\n: '\nE$F\ntouch /srv/x\n: '\n":    "?",
	"cat <<\"E\\\\\"\nE\\\\\n: '\nE\\\ntouch /srv/x\n: '\n":    "?",
	"cat <<\"\\$E\"\n\\$E\n: '\n$E\ntouch /srv/x\n: '\n":       "?",
	"cat <<$'E'\na\nE":    "?",
	"cat <<''\na\n\n":     "?",
	"cat <<E'F'\na\nEF":   "?",
	"cat <<$E\na\n$E":     "?",
	"cat <<E\\\nF\na\nEF": "?",

	// a comment in a command substitution in braces
	"false && : ${ : # } ; touch /srv/x\n}": "?",
	"false && : ${|: # } ; touch /srv/x\n}": "?",

	// words after a redirection of both streams
	"echo a &>/dev/null touch /srv/x":        "? r:/srv/x",
	"echo a &>>/dev/null touch /srv/x":       "? r:/srv/x",
	"(echo a 2>&1 &>/dev/null touch /srv/x)": "? r:/srv/x",
	"sh -c 'echo a &>/dev/null touch b'":     "?",

	// backquotes in backquotes
	"echo `echo \\`echo '\\`; touch /srv/x; echo \\`'\\``": "?",
	"echo `echo \\`echo \\\\\\`touch /srv/x\\\\\\`\\``":    "? r:/srv/x`",
	"echo `tr\\`printf uncate\\` -s 0 /srv/x`":             "? r:/srv/x",
	"echo `echo \\`cat a\\``":                              "? r:/srv/a",
	"echo \"`echo \\`cat a\\``\"":                          "? r:/srv/a",
}

func TestAmbiguousTextIsOpaqueAndUnresolved(t *testing.T) {
	analyzeAll(t, "/srv", ambiguousTexts)
	c := mustNew(t)
	if got := c.script("ls # c \\\n", corpusHost, 1); got != of(Read, Opaque) {
		t.Errorf("a nested script: classes %v, want read and opaque", got.list())
	}
	for in := range ambiguousTexts {
		if got := c.Analyze(in, corpusHost, "/srv"); !got.Unresolved || !slices.Contains(got.Classes, Opaque) {
			t.Errorf("%q: classes %v, unresolved %v, want opaque and unresolved", in, got.Classes, got.Unresolved)
		}
	}
}

// Continued lines, comments, here-documents and quotes that every shell reads
// as the parser does add nothing.
func TestClearTextStaysAsItIs(t *testing.T) {
	analyzeAll(t, "/srv", map[string]string{
		"cat a \\\n  b":                                                 "r:/srv/a r:/srv/b",
		"echo a &\\\n>/dev/null touch b":                                "w:/srv/b",
		"cat a # c\ncat b":                                              "r:/srv/a r:/srv/b",
		"cat a # c \\\\\ncat b":                                         "r:/srv/a r:/srv/b",
		"grep 'a # c' \\\n  b":                                          "r:/srv/b",
		"cat a;# c\necho $(# c\ncat /srv/c)\n(cat d # c\n)":             "r:/srv/a r:/srv/c r:/srv/d",
		"cat <<E\nend\nE\ncat b":                                        "r:/srv/b",
		"echo ${x:${#y}:1} ${x:2}; cat b":                               "r:/srv/b",
		"(cat <<E)\na\nE\ncat b":                                        "r:/srv/b",
		"cat <<E; cat <<F\n$(echo a)\nE\na\nF\ncat b":                   "r:/srv/b",
		"# c\ncat a":                                                    "r:/srv/a",
		"cat <<'E' > a\nx \\\n  y ${z:-'}\nE\ncat b":                    "r:/srv/b w:/srv/a",
		"cat <<-E > a\n\tx\n\tE\ncat b":                                 "r:/srv/b w:/srv/a",
		"cat <<A <<B\n1\nA\n2\nB\ncat b":                                "r:/srv/b",
		"echo \"${x:-a}\" '${y}' ${z:-'a b'}\ncat b":                    "r:/srv/b",
		"echo \"${x:-'a b'}\" \"${x%\"$y\"}\" \"${x%\"${y}\"}\"\ncat b": "r:/srv/b",
		"echo \"$(cat <<'E'\na (b)\nE\n)\"\ncat b":                      "r:/srv/b",
		"echo \"${x:-$(cat 'a')}\"\ncat b":                              "r:/srv/a r:/srv/b",
	})
}

// files are texts as people write them with a here-document.
var files = map[string]string{
	"YAML":      "app:\n  name: \"web\" # it's the site\n  run: |\n    echo {{ item }} && ls\n  text: >-\n    a (b)\n",
	"JSON":      "{\n  \"a\": [1, 2],\n  \"b\": \"it's \\\\\"c\\\\\"\"\n}\n",
	"Makefile":  "V := 1\nall: a.o\n\tcc -o $@ $< \\\n\t  -O2\n.PHONY: all # EOFs\n",
	"SQL":       "BEGIN;\nUPDATE t SET a = 'it''s' WHERE b < 5;\nDO $$ BEGIN PERFORM f(1); END $$;\nCOMMIT;\n",
	"unit file": "[Service]\nExecStart=/usr/bin/app --port 80 \\\n  --name web\nExecReload=/bin/kill -HUP $MAINPID\nRestart=always\n",
	"compose":   "services:\n  db:\n    image: \"postgres:${TAG:-16}\"\n    command: [\"sh\", \"-c\", \"ls >/tmp/x\"]\n",
	"script":    "#!/bin/sh\n# don't edit\nif [ -f /etc/a ]; then curl -s \\\n  -H 'A: b' \\\n  http://localhost; fi\nEOF_COUNT=1\necho EOF\n",
	"nginx":     "server {\n  listen 80;\n  location ~ \\.php$ { return 200 \"a\"; }\n}\n",
	"text":      "the EOF of a text, (END)\n\n- EOFs\n  EOF\nit is $5 `date`\n",
}

// quotedFiles hold what an unquoted here-document would expand.
var quotedFiles = map[string]string{
	"Makefile": "V := $$(git describe)\nall:\n\tfor i in $$(ls); do echo $${i}; done\n",
	"compose":  "environment:\n  D: $${POSTGRES_DB}\n",
	"script":   "awk '{ print $\\\n1 }' <\\\na >\\\nb; echo \"${x:-'}\" `ls` \\\n$(ls\n",
}

// A file written with a here-document is read in one way, whatever its text.
func TestFileInHeredocStaysAsItIs(t *testing.T) {
	c := mustNew(t)
	check := func(name, in string) {
		if got := summary(c.Analyze(in, corpusHost, "/srv")); got != sortedTokens("r:/srv/b w:/srv/f") {
			t.Errorf("%s: %q: got %s, want the two paths", name, in, got)
		}
	}
	for name, text := range files {
		for _, stop := range []string{"EOF", "'EOF'", "\"EOF\"", "\\EOF"} {
			check(name, "cat > f <<"+stop+"\n"+text+"EOF\ncat b")
		}
		check(name, "tee f <<-EOF >/dev/null\n"+text+"\tEOF\ncat b\n")
	}
	for name, text := range quotedFiles {
		check(name, "cat > f <<'EOF'\n"+text+"EOF\ncat b")
		check(name, "cat <<\\EOF > f\n"+text+"EOF\ncat b")
	}
}

// The common forms of a here-document are read in one way.
func TestPlainHeredocStaysAsItIs(t *testing.T) {
	analyzeAll(t, "/srv", map[string]string{
		"cat > f <<EOF\nHOST=$HOME\nUSER=${USER:-me} $(date)\nEOF":                  "w:/srv/f",
		"cat > f <<EOF\nHOST=$HOME\nEOF\ncat b\n":                                   "r:/srv/b w:/srv/f",
		"cat <<'EOF' > f\nit's \"a\" $x ${y `z \\\n\\n\nEOF\ncat b":                 "r:/srv/b w:/srv/f",
		"cat <<\"EOF\" > f\nit's $x\nEOF\ncat b":                                    "r:/srv/b w:/srv/f",
		"cat <<-EOF > f\n\ta\n\t\tb\n\tEOF\ncat b":                                  "r:/srv/b w:/srv/f",
		"cat <<-'EOF' > f\n\ta\nb\nEOF\ncat b":                                      "r:/srv/b w:/srv/f",
		"cat << EOF > f\na\n\n\nb\nEOF\ncat b":                                      "r:/srv/b w:/srv/f",
		"cat <<EOF\nEOF\ncat b":                                                     "r:/srv/b",
		"cat <<-EOF\n\tEOF\ncat b":                                                  "r:/srv/b",
		"cat <<'EOF'\n\nEOF\ncat b":                                                 "r:/srv/b",
		"cat <<'END OF FILE'\na\nEND OF FILE\ncat b":                                "r:/srv/b",
		"cat <<EOF | sort # c\nb\nEOF\ncat b":                                       "r:/srv/b",
		"cat <<EOF && cat b\na\nEOF":                                                "r:/srv/b",
		"cat <<EOF | (cat b)\na\nEOF":                                               "r:/srv/b",
		"while true; do cat b; done <<EOF\na\nEOF":                                  "r:/srv/b",
		"if cat <<EOF; then\na\nEOF\ncat b; fi":                                     "r:/srv/b",
		"(\ncat <<EOF\na\nEOF\ncat b\n)":                                            "r:/srv/b",
		"case x in x) cat <<EOF\na\nEOF\ncat b\nesac":                               "r:/srv/b",
		"echo \"$(cat <<EOF\nhello\nEOF\n)\"\ncat b":                                "r:/srv/b",
		"cat > f <<'EOF'\ndatabase: $${POSTGRES_DB}\nEOF\ncat b":                    "r:/srv/b w:/srv/f",
		"cat > f <<'EOF'\nV := $$(git describe)\nEOF\ncat b":                        "r:/srv/b w:/srv/f",
		"grep '$${x}' b; echo '$$(date)' $$ \"$$\"":                                 "r:/srv/b",
		"cat <<EOF\n\tEOF\nEOF\ncat b":                                              "r:/srv/b",
		"cat <<'EOF'\nE\\\nOF\na\\\nEOF\ncat b":                                     "r:/srv/b",
		"cat <<EOF\nEOF_X=(a)\nEOF\ncat b":                                          "r:/srv/b",
		"cat <<A; sort | cat <<B\n1\nA\n2\nB\ncat b":                                "r:/srv/b",
		"git commit -m \"$(cat <<'EOF'\nfix (a)\n\nrun x \\\n  -y\nEOF\n)\"; cat b": "r:/srv/b",
		"echo \"$(cat <<'EOF'\nfix (a)\n\nrun x \\\n  -y\nEOF\n)\"; cat b":          "r:/srv/b",
		"cat <<EOF\na & b \\\\\nc & d \\\n e\nEOF\ncat b":                           "r:/srv/b",
		"cat <<EOF\nx\\\\\\\nE\\\nO\nEOF\ncat b":                                    "r:/srv/b",
		"git commit -m \"$(cat <<'EOF'\nfix the EOF\n\n EOF_COUNT\nEOF\n)\"; cat b": "r:/srv/b",
		"echo $x{a} \"$?(b)\"; cat b # c":                                           "r:/srv/b",
		"cat <<A <<-B\n1\nA\n\t2\n\tB\ncat b":                                       "r:/srv/b",
		"cat <<A <<B\nA\nB\ncat b":                                                  "r:/srv/b",
		"cat <<E1\na\nE1\ncat <<E2\nb\nE2\ncat b":                                   "r:/srv/b",
		"sh -c 'cat <<EOF\na\nEOF\ncat b'":                                          "r:/srv/b",
		"cat b &>/dev/null; cat a &>>/dev/null | cat -; { cat c; } &>/dev/null":     "r:/srv/a r:/srv/b r:/srv/c",
		"cat b >&/dev/null; cat a 2>&1 -":                                           "r:/srv/a r:/srv/b",
	})
}

// A command keeps every class and every path it has when CR LF ends its line.
func TestAmbiguousTextKeepsWhatWasFound(t *testing.T) {
	c := mustNew(t)
	if got := join(c.Classify("rm -rf /srv/x\r\n", corpusHost)); got != "destructive,opaque" {
		t.Errorf("rm -rf with CR LF: got %s, want destructive,opaque", got)
	}
	var inputs []string
	for _, r := range loadCorpus(t) {
		inputs = append(inputs, r.command)
	}
	for _, r := range loadPaths(t) {
		inputs = append(inputs, r.command)
	}
	for _, in := range inputs {
		plain, crlf := c.Analyze(in, corpusHost, "~"), c.Analyze(in+"\r\n", corpusHost, "~")
		if lost := missing(plain.Classes, crlf.Classes); len(lost) > 0 {
			t.Errorf("%q: classes %v are lost with CR LF", in, lost)
		}
		if lost := missing(plain.Paths, crlf.Paths); len(lost) > 0 {
			t.Errorf("%q: paths %v are lost with CR LF", in, lost)
		}
		if !crlf.Unresolved || !slices.Contains(crlf.Classes, Opaque) {
			t.Errorf("%q with CR LF: classes %v, unresolved %v", in, crlf.Classes, crlf.Unresolved)
		}
	}
}

// missing are the elements of want that got lacks.
func missing[T comparable](want, got []T) []T {
	return slices.DeleteFunc(slices.Clone(want), func(v T) bool { return slices.Contains(got, v) })
}
