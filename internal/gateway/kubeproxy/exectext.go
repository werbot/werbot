package kubeproxy

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/werbot/werbot/internal/gateway"
)

// plainWord is an argument that reads the same without quotes.
var plainWord = regexp.MustCompile(`^[\w@%+=:,./-]+$`)

// text is the command as the child session names it and the rules read it: a shell
// would run exactly its arguments. Lines and tabs stay, for the scripts of `sh -c`, and
// a NUL, which unrecordable refuses.
func (x execRequest) text() string {
	if x.Command == nil {
		return x.Verb // no known program: opaque to the rules
	}
	return shellWords(x.Command, "\n\t\x00")
}

// approval is what the approvers read and what a granted approval is matched by. No
// two requests that differ in a part of it have the same text, and nothing a client
// wrote starts a line or hides: its names are quoted, its characters that do not
// print are escaped.
func (x execRequest) approval() string {
	container, terminal, input := "not named, the default one", "without", "without"
	if x.Container != "" {
		container = strconv.QuoteToASCII(x.Container)
	}
	if x.TTY {
		terminal = "with"
	}
	if x.Stdin {
		input = "with" // what a shell runs then is not in the text
	}
	place := fmt.Sprintf("namespace %s, pod %s, container %s, %s a terminal, %s input",
		strconv.QuoteToASCII(x.Namespace), strconv.QuoteToASCII(x.Pod), container, terminal, input)
	if x.Command == nil {
		return "attach to " + place
	}
	return "exec in " + place + ": " + shellWords(x.Command, "")
}

// shellWords joins args with a space, each quoted where a shell would else read it as
// something else: a first word with "=" would be an assignment, `time` a keyword without
// the options of the program (any other keyword is opaque as it is). One with a character
// that does not print, but for those in raw, is written as $'…' with escapes, which the
// rules take for opaque: parsers differ in what they make of such characters.
func shellWords(args []string, raw string) string {
	words := make([]string, len(args))
	for i, a := range args {
		switch {
		case strings.ContainsFunc(a, func(r rune) bool { return !visible(r) && !strings.ContainsRune(raw, r) }):
			q := quoteHidden(a)
			words[i] = "$'" + strings.ReplaceAll(q[1:len(q)-1], "'", `\'`) + "'"
		case !plainWord.MatchString(a), i == 0 && (a == "time" || strings.Contains(a, "=")):
			words[i] = gateway.ShellQuote(a)
		default:
			words[i] = a
		}
	}
	return strings.Join(words, " ")
}

// visible reports a character that shows as itself. strconv.IsPrint lets some pass that a
// reader does not see: fillers, joiners, variation selectors and the empty braille cell.
func visible(r rune) bool {
	return strconv.IsPrint(r) && r != '\u2800' && !unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// quoteHidden is strconv.Quote that escapes every character that is not visible.
func quoteHidden(s string) string {
	var b strings.Builder
	for _, r := range strconv.Quote(s) {
		if visible(r) {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	return b.String()
}
