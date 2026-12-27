package shellclass

import (
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// integerVars are integers from the start: bash calculates what they are given.
var integerVars = []string{"BASHPID", "HISTCMD", "LINENO", "OPTIND", "RANDOM", "SECONDS", "SRANDOM"}

// evaluates reports that bash calculates or expands a value once more somewhere
// in f, the parse of src. The value may then run commands that f does not hold.
func evaluates(src string, f *syntax.File) bool {
	found := false
	syntax.Walk(f, func(n syntax.Node) bool {
		found = found || evaluatesAt(src, n)
		return !found
	})
	return found
}

func evaluatesAt(src string, n syntax.Node) bool {
	if evaluatesValue(n) || !constant(calculation(n)) {
		return true
	}
	switch n := n.(type) {
	case *syntax.ParamExp:
		return evaluatesParam(n)
	case *syntax.Redirect:
		return n.N != nil && strings.Contains(n.N.Value, "[")
	case *syntax.Word:
		return indexedDescriptor(src, spanOf(n))
	case *syntax.DblQuoted:
		return n.Dollar // the translation is expanded
	case *syntax.CallExpr:
		return evaluatesCall(words(n.Args))
	}
	return false
}

// calculation returns what bash calculates of n itself, nil for nothing.
func calculation(n syntax.Node) syntax.ArithmExpr {
	switch n := n.(type) {
	case *syntax.ArithmExp:
		return n.X
	case *syntax.Assign:
		return n.Index
	case *syntax.ArrayElem:
		return n.Index
	}
	return nil
}

// evaluatesValue reports a value that bash calculates or expands because of the
// name of the variable: an integer, unless it is given a number, or the prompt of the trace.
func evaluatesValue(n syntax.Node) bool {
	name := given(n)
	return name == "PS4" || slices.Contains(integerVars, name) && !givesNumber(n)
}

// given returns the name of the variable that n gives a value.
func given(n syntax.Node) string {
	switch n := n.(type) {
	case *syntax.Assign:
		if n.Name != nil {
			return n.Name.Value
		}
	case *syntax.ParamExp:
		if n.Param != nil && paramSets(n) {
			return n.Param.Value
		}
	case *syntax.WordIter:
		return n.Name.Value
	case *syntax.Redirect:
		if n.N != nil {
			name, _, _ := strings.Cut(strings.Trim(n.N.Value, "{}"), "[")
			return name
		}
	}
	return ""
}

func givesNumber(n syntax.Node) bool {
	a, ok := n.(*syntax.Assign)
	return ok && a.Array == nil && (a.Value == nil || constant(a.Value))
}

// evaluatesParam: an index, an offset or a length that is calculated, "@P", and
// "${!name}" with the name in a value.
func evaluatesParam(p *syntax.ParamExp) bool {
	if !constant(p.Index) || p.Slice != nil && (!constant(p.Slice.Offset) || !constant(p.Slice.Length)) {
		return true
	}
	if p.Exp != nil && p.Exp.Op == syntax.OtherParamOps && p.Exp.Word.Lit() == "P" {
		return true
	}
	return p.Excl && p.Names == 0 && !wholeArray(p.Index)
}

func wholeArray(index syntax.ArithmExpr) bool {
	w, ok := index.(*syntax.Word)
	return ok && (w.Lit() == "@" || w.Lit() == "*")
}

var number = regexp.MustCompile(`^([0-9]+(#\w+)?|0[xX][0-9a-fA-F]+)$`)

// constant reports a calculation of numbers only: bash finds no name in it whose value it would calculate too.
func constant(x syntax.ArithmExpr) bool {
	switch x := x.(type) {
	case nil:
		return true
	case *syntax.BinaryArithm:
		return constant(x.X) && constant(x.Y)
	case *syntax.UnaryArithm:
		return constant(x.X)
	case *syntax.ParenArithm:
		return constant(x.X)
	case *syntax.Word:
		return constantWord(x)
	}
	return false
}

func constantWord(x *syntax.Word) bool {
	w := newWord(x)
	return w.lit && number.MatchString(w.text) || wholeArray(x) || len(x.Parts) == 1 && numberParam(x.Parts[0])
}

// numberParam reports "$#", "$?", "$$", "$!" and "${#name}", which hold a number.
// An index in it is looked at with its own node.
func numberParam(p syntax.WordPart) bool {
	n, ok := p.(*syntax.ParamExp)
	return ok && (n.Length || n.Short && slices.Contains([]string{"#", "?", "$", "!"}, n.Param.Value))
}

// indexedDescriptor reports "{name[index]}" right before a redirection, which the
// parser takes for a word when the index is more than a plain word: bash
// calculates the index and gives the variable the descriptor.
func indexedDescriptor(src string, w span) bool {
	if src[w.from] != '{' {
		return false
	}
	next := src[w.to:]
	name := strings.ReplaceAll(src[w.from:w.to], "\\\n", "")
	return next != "" && (next[0] == '<' || next[0] == '>') && indexed.MatchString(name) && strings.HasSuffix(name, "]}")
}

var indexed = regexp.MustCompile(`^\{\w+\[`)

// evaluatesCall: "PS4=…" for a child shell, test, and the builtins that give a value
// to a name they get as an argument.
func evaluatesCall(args []word) bool {
	if slices.ContainsFunc(args, func(a word) bool { return strings.HasPrefix(a.text, "PS4=") }) {
		return true
	}
	if len(args) == 0 {
		return false
	}
	name := unwrapName(args)
	rest := args[slices.IndexFunc(args, func(a word) bool { return normalizeName(a.text) == name })+1:]
	if name == "test" || name == "[" {
		return evaluatesTest(rest)
	}
	return fromBraces(args[0]) || slices.Contains(declarers, name) || slices.ContainsFunc(givenNames(name, rest), calculatedName)
}

// givenNames returns the arguments that the builtin name may take for names; printf
// takes one only behind "-v", which may come from a value.
func givenNames(name string, args []word) []word {
	switch {
	case slices.Contains(givers, name):
		return args
	case name == "printf" && len(args) > 0 && (strings.HasPrefix(args[0].text, "-v") || strings.HasPrefix(args[0].text, "-"+marker) || fromBraces(args[0])):
		return args[:min(2, len(args))]
	}
	return nil
}

var (
	givers = strings.Fields("read unset mapfile readarray getopts wait")
	// declarers behind "command"; in a line of their own they are no call.
	declarers = strings.Fields("let declare typeset local export readonly")
	// indexedName starts the name of an element.
	indexedName = regexp.MustCompile(`^[A-Za-z_]\w*\[`)
)

// calculatedName reports a name, also right behind "-v", of an integer or with an index
// that is no number, or one that comes from a value or from braces and may be such a name.
func calculatedName(a word) bool {
	name := strings.TrimPrefix(a.text, "-v")
	return slices.Contains(integerVars, name) || indexedName.MatchString(name) && !plainRef.MatchString(name) ||
		strings.HasPrefix(name, marker) || fromBraces(a)
}

// fromBraces reports a word that braces turn into others, the first maybe an option.
func fromBraces(a word) bool {
	return a.glob && strings.Contains(a.text, "{") && strings.ContainsAny(a.text[:1], "{-"+marker)
}

var (
	// plainRef is an operand of "-v" without a calculation.
	plainRef = regexp.MustCompile(`^[A-Za-z_]\w*(\[([0-9]+|[@*])\])?$`)
	// testJoins are the words that make the word before them an operand.
	testJoins = strings.Fields("= == != < > -eq -ne -lt -le -gt -ge -nt -ot -ef -a -o ) ]")
)

// evaluatesTest reports "-v", or a value that may be "-v", before an operand that
// is no plain name: its index is calculated. Braces may hold both.
func evaluatesTest(args []word) bool {
	if slices.ContainsFunc(args, fromBraces) {
		return true
	}
	for i := range len(args) - 1 {
		a, next := args[i], args[i+1]
		harmless := plainRef.MatchString(next.text) || slices.Contains(testJoins, next.text)
		if !harmless && (a.text == "-v" || maybeOption(a)) {
			return true
		}
	}
	return false
}

// maybeOption reports a word with a value in it that may turn into an option.
func maybeOption(a word) bool {
	return !a.lit && (strings.HasPrefix(a.text, marker) || strings.HasPrefix(a.text, "-"))
}
