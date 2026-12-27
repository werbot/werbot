package mysql

import (
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// funcClass maps the built-in functions that are not read to their class.
// nextval and setval also write the sequence they name.
var funcClass = map[string]shellclass.Class{
	"load_file": shellclass.Secrets,
	"nextval":   shellclass.Write, "setval": shellclass.Write,
	"get_lock": shellclass.Write, "release_lock": shellclass.Write, "release_all_locks": shellclass.Write,
}

// safeFuncs are the read built-in functions that both MySQL 8.4 ("Built-In
// Function and Operator Reference") and MariaDB 11 have, in lower case, as the
// TiDB parser names them, plus lastval. A name built in on one server only is
// free for a stored or loadable function on the other, and an unqualified call
// of any other name may run one: opaque.
var safeFuncs = toSet(
	// flow control, comparison, information
	"if", "ifnull", "nullif", "coalesce", "greatest", "least", "interval", "isnull", "strcmp",
	"benchmark", "charset", "coercibility", "collation", "connection_id", "current_role", "current_user",
	"database", "found_rows", "last_insert_id", "row_count", "schema", "session_user", "system_user",
	"user", "version", "sleep", "name_const", "is_free_lock", "is_used_lock",
	// numbers
	"abs", "acos", "asin", "atan", "atan2", "ceil", "ceiling", "conv", "cos", "cot", "crc32", "degrees",
	"exp", "floor", "ln", "log", "log2", "log10", "mod", "pi", "pow", "power", "radians", "rand", "round",
	"sign", "sin", "sqrt", "tan", "truncate",
	// strings
	"ascii", "bin", "bit_count", "bit_length", "char_func", "char_length", "character_length", "concat",
	"concat_ws", "elt", "export_set", "field", "find_in_set", "format", "from_base64", "hex", "insert_func",
	"instr", "lcase", "left", "length", "locate", "lower", "lpad", "ltrim", "make_set", "mid", "oct",
	"octet_length", "ord", "position", "quote", "repeat", "replace", "reverse", "right", "rpad", "rtrim",
	"soundex", "space", "substr", "substring", "substring_index", "to_base64", "trim", "ucase", "unhex",
	"upper", "weight_string", "regexp_instr", "regexp_replace", "regexp_substr", "extractvalue",
	"updatexml", "convert",
	// date and time
	"adddate", "addtime", "convert_tz", "curdate", "current_date", "current_time", "current_timestamp",
	"curtime", "date", "date_add", "date_format", "date_sub", "datediff", "day", "dayname", "dayofmonth",
	"dayofweek", "dayofyear", "extract", "from_days", "from_unixtime", "get_format", "hour", "last_day",
	"localtime", "localtimestamp", "makedate", "maketime", "microsecond", "minute", "month", "monthname",
	"now", "period_add", "period_diff", "quarter", "sec_to_time", "second", "str_to_date", "subdate",
	"subtime", "sysdate", "time", "time_format", "time_to_sec", "timediff", "timestamp", "timestampadd",
	"timestampdiff", "to_days", "to_seconds", "unix_timestamp", "utc_date", "utc_time", "utc_timestamp",
	"week", "weekday", "weekofyear", "year", "yearweek",
	ast.DateLiteral, ast.TimeLiteral, ast.TimestampLiteral,
	// encryption, hashing, UUID, network
	"aes_decrypt", "aes_encrypt", "compress", "uncompress", "uncompressed_length", "md5", "sha", "sha1",
	"sha2", "random_bytes", "uuid", "uuid_short", "inet_aton", "inet_ntoa", "inet6_aton", "inet6_ntoa",
	"is_ipv4", "is_ipv4_compat", "is_ipv4_mapped", "is_ipv6",
	// JSON
	"json_array", "json_array_append", "json_array_insert", "json_contains", "json_contains_path",
	"json_depth", "json_extract", "json_insert", "json_keys", "json_length", "json_merge",
	"json_merge_patch", "json_merge_preserve", "json_object", "json_overlaps", "json_quote", "json_remove",
	"json_replace", "json_search", "json_set", "json_type", "json_unquote", "json_valid", "json_value",
	"json_memberof",
	// spatial
	"point", "linestring", "polygon", "multipoint", "multilinestring", "multipolygon", "geometrycollection",
	"st_astext", "st_aswkt", "st_asbinary", "st_aswkb", "st_asgeojson", "st_geomfromtext", "st_geomfromwkb",
	"st_geomfromgeojson", "st_distance", "st_distance_sphere", "st_contains", "st_within", "st_intersects",
	"st_x", "st_y", "st_srid", "mbrcontains", "mbrwithin", "mbrintersects",
	// sequences (C23)
	"lastval",
)

// aggregates are the aggregate and window functions both servers have, as the
// parser names them (STD and STDDEV are stddev_pop, VARIANCE is var_pop).
var aggregates = toSet(
	"count", "sum", "avg", "min", "max", "group_concat", "bit_and", "bit_or", "bit_xor", "stddev_pop",
	"stddev_samp", "var_pop", "var_samp", "json_arrayagg", "json_objectagg", "row_number", "rank",
	"dense_rank", "cume_dist", "percent_rank", "ntile", "lead", "lag", "first_value", "last_value", "nth_value",
)

// spoofable maps the names the parser gives to keyword syntax (CHAR(…),
// INSERT(…), MEMBER OF, DATE '…') to a marker: a text holding the marker may
// call a stored function of that name, so the call is safe only without it.
var spoofable = map[string]string{
	"char_func": "char_func", "insert_func": "insert_func", "json_memberof": "json_memberof",
	ast.DateLiteral: "dateliteral", ast.TimeLiteral: "timeliteral", ast.TimestampLiteral: "timestampliteral",
}

// call adds the class of a function call: a qualified or unknown function,
// or one not written as a plain call, is opaque.
func (r *refs) call(f *ast.FuncCallExpr) {
	name := f.FnName.L
	r.spelled(f.OriginTextPosition())
	if c, ok := funcClass[name]; ok && f.Schema.L == "" {
		r.classes = sqlclass.Merge(r.classes, set{c})
		if c == shellclass.Write && len(f.Args) > 0 {
			if t, ok := f.Args[0].(*ast.TableNameExpr); ok {
				r.write(t.Name)
			}
		}
		return
	}
	if f.Schema.L != "" || !r.safe(name) {
		r.classes = sqlclass.Merge(r.classes, cOpaque)
	}
}

// aggregate checks an aggregate or window function: an unknown name (TiDB
// has its own, such as approx_count_distinct) is opaque.
func (r *refs) aggregate(name string, pos int) {
	r.spelled(pos)
	if !aggregates[strings.ToLower(name)] {
		r.classes = sqlclass.Merge(r.classes, cOpaque)
	}
}

// spelled makes a call opaque when its name at pos is quoted, hidden behind
// a wrapper (the ODBC escape {fn …}, DEFAULT (…)) or followed by space or a
// comment before "(": the server reads such a spelling of a
// keyword built-in (COUNT, NOW, MID, …) as a call of a stored or loadable
// function. Spellings the server keeps as built-ins become opaque too: only
// stricter.
func (r *refs) spelled(pos int) {
	s := r.src
	if pos < 0 || pos >= len(s) {
		return
	}
	if !identChar(s[pos]) { // a quote, or a wrapper the parser moved the offset to: {fn …}, (…)
		r.classes = sqlclass.Merge(r.classes, cOpaque)
		return
	}
	end := pos
	for end < len(s) && identChar(s[end]) {
		end++
	}
	if gap := skipGap(s, end); gap > end && gap < len(s) && s[gap] == '(' {
		r.classes = sqlclass.Merge(r.classes, cOpaque)
	}
}

func identChar(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || ('0' <= c && c <= '9') || ('a' <= c|0x20 && c|0x20 <= 'z')
}

// skipGap returns the index after the white space and comments at i.
func skipGap(s string, i int) int {
	for i < len(s) {
		switch {
		case strings.IndexByte(" \t\n\r\f\v", s[i]) >= 0:
			i++
		case strings.HasPrefix(s[i:], "/*"):
			i = after(s, i+2, "*/")
		case s[i] == '#' || (strings.HasPrefix(s[i:], "--") && (i+2 == len(s) || s[i+2] <= ' ')):
			i = after(s, i, "\n")
		default:
			return i
		}
	}
	return i
}

// after returns the index after the first end at or after i, or len(s).
func after(s string, i int, end string) int {
	if k := strings.Index(s[i:], end); k >= 0 {
		return i + k + len(end)
	}
	return len(s)
}

func (r *refs) safe(name string) bool {
	if !safeFuncs[name] {
		return false
	}
	marker, ok := spoofable[name]
	if !ok {
		return true
	}
	return !r.holds(marker)
}

// holds reports whether the text holds marker, searched once for a text.
func (r *refs) holds(marker string) bool {
	has, known := r.markers[marker]
	if !known {
		if r.markers == nil {
			r.markers = map[string]bool{}
		}
		has = strings.Contains(r.lowerSrc(), marker)
		r.markers[marker] = has
	}
	return has
}

func toSet(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}
