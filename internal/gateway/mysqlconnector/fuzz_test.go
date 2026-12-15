package mysqlconnector

import (
	"bufio"
	"bytes"
	"io"
	"runtime"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway"
)

// memSlack covers the fixed buffers and bookkeeping of one pass.
const memSlack = 64 << 10

// allocated is the heap bytes run allocates.
func allocated(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// relayAll relays every reply of db as kind until the stream fails; each
// reply consumes a packet at least, so a finite stream ends the loop.
func relayAll(t *testing.T, db []byte, kind respKind, binary bool, hook rowHook, mask func([]byte) ([]byte, error)) {
	src := bufio.NewReader(bytes.NewReader(db))
	dst := bufio.NewWriter(io.Discard)
	for i := 0; ; i++ {
		if i > len(db)/4+1 {
			t.Fatalf("kind %d: relay does not end", kind)
		}
		if _, err := relay(dst, src, kind, binary, hook, mask); err != nil {
			return
		}
	}
}

// maskingCutter masks rows as a masked session does, fails on rows it cannot
// read (nil) and stops every third row.
func maskingCutter() rowHook {
	n := 0
	return func(p []byte, binary bool, cols []field) ([]byte, string, error) {
		if n++; n%3 == 0 {
			return nil, "werbot: result truncated at 2 rows", nil
		}
		if !binary {
			out, _ := maskTextRow(nil, p, masking(maskSecret))
			return out, "", nil
		}
		out, _ := maskBinaryRow(nil, p, cols, masking(maskSecret))
		return out, "", nil
	}
}

var kinds = []respKind{respResult, respPrepare, respRows, respSingle, respFields}

// FuzzMySQLPacket feeds arbitrary client and database streams through the
// packet reader, every reply kind of the relay (text and binary, with and
// without a row hook, with a session's mask and filter), the parameter
// decoder and the row maskers: no input panics, every relay ends on a
// finite stream, and memory follows the input, not the lengths it claims.
func FuzzMySQLPacket(f *testing.F) {
	more := autocommit | mysql.SERVER_MORE_RESULTS_EXISTS
	f.Add(join(pkt(0, []byte("\x03SELECT 1")), pkt(0, []byte{0x17, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 3, 0, 1, 0, 0, 0})),
		join(pkt(1, okPacket(more)), resultset(2, autocommit, textRow([]byte("1"), nil))))
	f.Add([]byte{0xff, 0xff, 0xff, 0}, join(pkt(1, []byte{0, 7, 0, 0, 0, 1, 0, 1, 0, 0, 0, 0}),
		pkt(2, colDef("?", 3)), pkt(3, eofPacket(0)), pkt(4, colDef("a", 3)), pkt(5, eofPacket(0))))
	f.Add([]byte{5, 0, 0, 0, 3}, join(pkt(1, []byte{1}), pkt(2, colDef("a", 3)),
		pkt(3, eofPacket(mysql.SERVER_STATUS_CURSOR_EXISTS)), pkt(1, []byte{0, 0, 1, 0, 0, 0}), pkt(2, eofPacket(0))))
	f.Add([]byte{0xfe, 0xff, 0xff, 0, 'x'}, join(pkt(1, []byte("\xfbfile")), pkt(1, errPacket(1146, "42S02", "werbot: x")), []byte{0xff, 0xff, 0xff, 1, 0xfe}))
	f.Add([]byte{}, join(pkt(1, []byte{1}), pkt(2, colDef("a", 3)), pkt(3, eofPacket(0)), []byte{0xfe, 0xff, 0xff, 4, 1, 2, 3}))
	secret := []byte("s3cr3t")
	f.Add([]byte{}, join(resultset(1, more, textRow(secret, nil), textRow([]byte("1"), []byte("x")), textRow([]byte("2"), secret)),
		pkt(1, errPacket(1105, "HY000", "bad s3cr3t"))))
	f.Add([]byte{}, join(pkt(1, []byte{1}), pkt(2, colDef("a", mysql.MYSQL_TYPE_VAR_STRING)), pkt(3, eofPacket(0)),
		pkt(4, append([]byte{0, 0}, lenStr(secret)...)), pkt(5, []byte{0, 0, 1, 'x'}), pkt(6, []byte{0, 0, 9}), pkt(7, eofPacket(0))))
	identity := func(p []byte, _ bool, _ []field) ([]byte, string, error) { return p, "", nil }
	f.Fuzz(func(t *testing.T, client, db []byte) {
		var buf []byte
		used := allocated(func() { // one measure per input: ReadMemStats stops the world
			for r := reader(client); ; {
				var err error
				if _, buf, err = readPacket(r, buf); err != nil {
					break
				}
			}
			for _, kind := range kinds {
				for _, binary := range []bool{false, true} {
					relayAll(t, db, kind, binary, nil, nil)
					relayAll(t, db, kind, binary, identity, nil)
				}
			}
		})
		passes := uint64(1 + 4*len(kinds))
		if limit := uint64(2*len(client)) + (passes-1)*uint64(2*len(db)) + passes*memSlack; used > limit {
			t.Fatalf("%d bytes allocated for %d+%d bytes of input", used, len(client), len(db))
		}
		for r := reader(client); ; {
			var err error
			if _, buf, err = readPacket(r, buf); err != nil {
				break
			}
			_, _, _ = decodeParams(buf, len(buf)%9, nil, nil)
			_, _ = maskTextRow(nil, buf, masking(maskSecret))
			_, _ = maskBinaryRow(nil, buf, fields(client[:min(len(client), 4)]...), masking(maskSecret))
		}
		for _, kind := range kinds {
			for _, binary := range []bool{false, true} {
				relayAll(t, db, kind, binary, maskingCutter(), newLimiter(gateway.SessionHooks{Mask: maskSecret}, func() {}).textFn())
				l := newLimiter(gateway.SessionHooks{Mask: maskSecret, Filter: gateway.NewFilter(&panFilter{})}, func() {})
				relayAll(t, db, kind, binary, l.reply(), l.textFn()) // the filter hook
			}
		}
	})
}
