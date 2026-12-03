package redis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func classOf(text string) []shellclass.Class {
	return sqlclass.Classify(Dialect, text, sqlclass.Options{}).Classes
}

func TestClassifyRedis(t *testing.T) {
	for want, texts := range map[shellclass.Class][]string{
		shellclass.Read: {
			"GET user:1", `get "user:1"`, "KEYS *", "SUBSCRIBE ch", "CLIENT SETNAME x", "client getname",
			"PING", "SELECT 1", "HELLO 3", "AUTH [masked]", "MULTI", "EXEC", "COMMAND DOCS", "PUBSUB CHANNELS",
			"OBJECT ENCODING k", "XINFO STREAM s", "MEMORY USAGE k", "INFO", "TIME", "SCAN 0", "DBSIZE",
		},
		shellclass.Write: {
			"set a b", "PUBLISH ch m", "SPUBLISH ch m", "DEL k", "XGROUP CREATE s g $", "HSETEX h EX 1 FIELDS 1 f v",
			"RESTORE k 0 x", "SORT k", "HIMPORT SET h f v", "ARSET a 0 v",
		},
		shellclass.Destructive: {"FLUSHALL", "flushdb async", "SWAPDB 0 1", "TRIMSLOTS RANGES 1 0 100"},
		shellclass.Privilege: {
			"CONFIG GET maxmemory", "config set maxmemory 1", "CLIENT KILL ID 5", "CLIENT LIST", "ACL WHOAMI",
			"ACL SETUSER bob", "SHUTDOWN", "MODULE LIST", "REPLICAOF NO ONE", "SLAVEOF NO ONE", "MONITOR",
			"DEBUG SLEEP 0", "CLUSTER INFO", "LATENCY LATEST", "SLOWLOG GET", "BGSAVE", "CLIENT PAUSE 1",
			"PFDEBUG GETREG k", "BACKUP START", "HOTKEYS GET",
		},
		shellclass.Egress: {"MIGRATE h 6379 k 0 10"},
		shellclass.Opaque: {
			`EVAL "return 1" 0`, "EVALSHA x 0", "EVAL_RO x 0", "FCALL f 0", "FUNCTION LOAD x", "SCRIPT LOAD x",
			"JSON.GET k", "NOPE", "", "   ", "CLIENT", "CLIENT NOPE", "CLIENT REPLY OFF", "RESET", `GET "a`,
			`GET k "v`, "GET k\x00", "CLIENT|KILL", "OBJECT", "FUNCTION DELETE f", "HIMPORT", "BACKUP", "HOTKEYS", "MEMORY", "XINFO", "XGROUP", "PUBSUB", "COMMAND",
			strings.Repeat("A", 100), "GET " + strings.Repeat("k", 100) + `"`,
		},
	} {
		for _, text := range texts {
			assert.Equal(t, []shellclass.Class{want}, classOf(text), "%q", text)
		}
	}
	assert.Equal(t, []shellclass.Class{shellclass.Opaque}, classOf("GET "+strings.Repeat("k", sqlclass.MaxText)), "over MaxText")

	r := Classifier{}.Classify("GET user:1", sqlclass.Options{SecretTables: []string{"*"}})
	assert.Nil(t, r.Tables)
	assert.Equal(t, 1, r.Statements)
}

// TestModuleCommandsOpaque: Redis 8 module commands carry @read or @write,
// but werbot keeps them opaque (O4).
func TestModuleCommandsOpaque(t *testing.T) {
	for _, text := range []string{
		"JSON.GET k", "json.set k $ 1", "FT.SEARCH idx *", "TS.ADD k * 1", "BF.ADD k a", "CF.ADD k a",
		"CMS.QUERY k a", "TOPK.LIST k", "TDIGEST.MAX k", "VADD k VALUES 1 1 e", "VSIM k ELE e",
	} {
		assert.Equal(t, []shellclass.Class{shellclass.Opaque}, classOf(text), text)
	}
}

func TestCommandTableKeys(t *testing.T) {
	for k, c := range commands {
		assert.Equal(t, strings.ToUpper(k), k)
		assert.NotContains(t, k, ".", "module commands stay out of the table (O4)")
		assert.LessOrEqual(t, len(k), maxKey, k)
		assert.Contains(t, classResults, c, k)
	}
}

func BenchmarkClassifyRedis(b *testing.B) {
	for b.Loop() {
		sqlclass.Classify(Dialect, "GET user:1", sqlclass.Options{})
	}
}
