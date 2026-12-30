package dbx_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	// mention is the table and the word after it, its alias unless a keyword.
	mention  = regexp.MustCompile(`(?i)\bmembership\b(?:\s+(?:AS\s+)?(\w+))?`)
	keywords = []string{"where", "on", "set", "using", "order", "group", "join", "left", "inner", "cross", "for", "limit", "union", "values"}
	comment  = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/`)
	// madeObject is what a migration creates or alters that can read the table later, and
	// its name.
	madeObject = regexp.MustCompile(`(?i)\b(?:CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP\w*\s+|RECURSIVE\s+|MATERIALIZED\s+)*|ALTER\s+)` +
		`(?:VIEW|FUNCTION|PROCEDURE|POLICY|RULE)\s+(?:IF\s+(?:NOT\s+)?EXISTS\s+)?"?(\w+)`)
	// statementBlock has the markers as goose reads them.
	statementBlock = regexp.MustCompile(`(?is)--\s*\+goose\s+StatementBegin\s*?\n(.*?)--\s*\+goose\s+StatementEnd`)
)

// howRead tells the condition of the mentions of the table in sql, at least one: that of
// each alias is looked for by its name, so a condition on another table does not count.
func howRead(sql string) string {
	aliases := map[string]int{}
	n := 0
	for _, m := range mention.FindAllStringSubmatch(sql, -1) {
		alias := m[1]
		if slices.Contains(keywords, strings.ToLower(alias)) {
			alias = ""
		}
		aliases[alias]++
		n++
	}
	kinds := map[string]bool{}
	for alias, mentions := range aliases {
		kinds[aliasRead(sql, alias, mentions)] = true
	}
	how := strings.Join(slices.Sorted(maps.Keys(kinds)), " and ")
	if n > 1 {
		how += fmt.Sprintf(" (%d mentions)", n)
	}
	return how
}

// aliasRead is howRead for the mentions of the table under alias, "" for none.
func aliasRead(sql, alias string, mentions int) string {
	if alias != "" {
		alias += `\.`
	}
	at := `(?:^|[^.\w])` + alias // without an alias the column is not qualified
	count := func(condition string) int { return len(regexp.MustCompile(`(?i)`+condition).FindAllString(sql, -1)) }
	perm, mark := count(at+`support_request_id IS NULL\b`), count(at+`support_request_id IS NOT NULL\b`)
	end := count(`\(` + alias + `expires_at IS NULL OR ` + alias + `expires_at > now\(\)\)`)
	switch [3]int{perm, mark, end} {
	case [3]int{}:
		if count(at+`role = 'owner'`) == mentions {
			return owners
		}
		return anyMember
	case [3]int{mentions, 0, 0}:
		return permanent
	case [3]int{0, 0, mentions}:
		return unexpired
	case [3]int{0, mentions, mentions}:
		return marked
	case [3]int{0, mentions, 0}:
		return told
	}
	return fmt.Sprintf("%d permanent, %d marked, %d not expired", perm, mark, end)
}

// fileReads has howRead of every read of file rel with the text src, by "rel name".
func fileReads(rel, src string) (map[string]string, error) {
	var texts map[string]string
	var err error
	switch {
	case strings.HasPrefix(rel, "migrations/"):
		texts = madeReads(src)
	case strings.HasSuffix(rel, ".sql"):
		texts = queryReads(src)
	default:
		texts, err = stringReads(src)
	}
	out := map[string]string{}
	for name, sql := range texts {
		sql = comment.ReplaceAllString(sql, " ") // a condition in a comment is none
		if mention.MatchString(sql) {
			out[rel+" "+name] = howRead(sql)
		}
	}
	return out, err
}

// queryReads are the queries of an sqlc file by name.
func queryReads(src string) map[string]string {
	out := map[string]string{}
	name := "(no name)"
	for line := range strings.Lines(src) {
		if rest, ok := strings.CutPrefix(line, "-- name: "); ok {
			name, _, _ = strings.Cut(rest, " ")
		}
		out[name] += line
	}
	return out
}

// madeReads are the views, functions, policies and rules that a migration creates, by
// name. Its other statements run once, or name the table for a key or a trigger.
func madeReads(src string) map[string]string {
	uncommented := func(sql string) string { return comment.ReplaceAllString(sql, " ") } // a comment may have a ;
	statements := strings.Split(uncommented(statementBlock.ReplaceAllString(src, ";")), ";")
	for _, block := range statementBlock.FindAllStringSubmatch(src, -1) {
		statements = append(statements, uncommented(block[1]))
	}
	out := map[string]string{}
	for _, s := range statements {
		if m := madeObject.FindStringSubmatch(s); m != nil {
			out[m[1]] += s
		}
	}
	return out
}

// stringReads are the strings of a Go file that name membership, by the name of their
// function, variable or constant.
func stringReads(src string) (map[string]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok {
			addStrings(out, fn.Name.Name, fn)
			continue
		}
		for _, s := range d.(*ast.GenDecl).Specs {
			if v, ok := s.(*ast.ValueSpec); ok {
				addStrings(out, v.Names[0].Name, v)
			}
		}
	}
	return out, nil
}

func addStrings(out map[string]string, name string, n ast.Node) {
	ast.Inspect(n, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil && mention.MatchString(s) {
				out[name] += s + "\n"
			}
		}
		return true
	})
}
