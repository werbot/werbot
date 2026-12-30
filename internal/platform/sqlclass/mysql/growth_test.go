package mysql

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// repeated is a text of about size bytes: head, then part again and again.
func repeated(head, part string, size int) string {
	return head + strings.Repeat(part, size/len(part))
}

// No text takes much longer than a plain one of its length and kind: a time
// that grows with the square of the length is more than ten times as long at
// these. Two lengths of one text would not do: the parser calls itself for
// every comment, and on a loaded host that alone grows faster than the text.
func TestClassifyTimeGrowsWithTheText(t *testing.T) {
	const size = 512 << 10
	for name, c := range map[string]struct{ text, plain string }{
		"strings side by side": {repeated("select", " 'a'", size), repeated("select 'a'", ",'a'", size)},
		"executable comments":  {repeated("select 1", "/*M!", size/2), repeated("select 1", "/*! ", size/2)},
		"date literals":        {repeated("select 1", ",date'2020-01-01'", size/2), repeated("select 1", ",date('2020-01-01')", size/2)},
		"names of a WITH": {
			repeated("with a as(select 1)", ",a as(select 1)", size/2) + repeated(" select 1", ",(select 1 from b)", size/2),
			repeated("select 1", ",(select 1 from b)", size),
		},
		"names of a WITH, locked": {
			repeated("with a as(select 1)", ",a as(select 1)", size/2) + repeated(" select 1 from b", ",b", size/8) + " for update",
			repeated("with a as(select 1)", ",a as(select 1)", size/2) + repeated(" select 1 from b", ",b", size/8),
		},
		"tables behind a USE": {
			"use " + strings.Repeat("a", size/8) + repeated(";select 1", ";select 1 from b", size/2),
			"use a" + repeated(";select 1", ";select 1 from b", size/2),
		},
		"joins":                   {repeated("select 1 from a", " join a", size/2), repeated("select 1 from a", ",a", size/2)},
		"joins of a list":         {joins(900) + " join (" + repeated("a", ",a", size/2) + ") join a", repeated("select 1 from a", ",a", size/2)},
		"joins of STRAIGHT_JOINs": {repeated(joins(900), " straight_join a", size), repeated("select 1 from a", " straight_join a", size)},
	} {
		t.Run(name, func(t *testing.T) {
			took := func(sql string) time.Duration {
				start := time.Now()
				Parser{}.Classify(sql, sqlclass.Options{})
				return time.Since(start)
			}
			text, plain := time.Hour, time.Hour
			for run := 0; run == 0 || (run < 5 && text >= 5*plain); run++ { // the shortest of several runs: other work slows single ones
				plain, text = min(plain, took(c.plain)), min(text, took(c.text))
			}
			assert.Less(t, text, 5*plain)
		})
	}
}
