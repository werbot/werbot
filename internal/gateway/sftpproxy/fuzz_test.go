package sftpproxy

import (
	"bytes"
	"reflect"
	"testing"
)

// FuzzPacket: raw bytes read as packets never panic and never hold more than
// MaxPacket; every packet goes through both parsers and the version check;
// a request that parses writes, reads and parses back to the same fields,
// and describe maps it without a panic.
func FuzzPacket(f *testing.F) {
	for _, c := range requestCases {
		f.Add(encode(f, c.p))
	}
	for _, c := range responseCases {
		f.Add(encode(f, c.p))
	}
	f.Add(encode(f, packet{typ: typeVersion, body: cat(u32(3), str("copy-data"), str("1"))}))
	f.Add(cat(u32(MaxPacket+1), []byte{typeData}))
	f.Add(cat(u32(0), encode(f, requestCases[0].p)))
	f.Fuzz(func(t *testing.T, data []byte) {
		r := bytes.NewReader(data)
		var buf []byte
		for {
			p, frame, err := readPacket(r, buf)
			if err != nil {
				return
			}
			buf = frame
			if len(p.body) > MaxPacket || cap(frame) > 4+MaxPacket {
				t.Fatalf("packet body %d, buffer cap %d over the limit", len(p.body), cap(frame))
			}
			_, _ = parseResponse(p)
			_ = checkVersion(p)
			if req, err := parseRequest(p); err == nil {
				reparse(t, p, req)
				_, _, _, _ = describe(req) // Ruling T4-c: never panics on a parsed request
			}
		}
	})
}

// reparse writes p, reads it back and checks it parses to req again.
func reparse(t *testing.T, p packet, req request) {
	t.Helper()
	q, _, err := readPacket(bytes.NewReader(encode(t, p)), nil)
	if err != nil {
		t.Fatalf("read back type %d: %v", p.typ, err)
	}
	got, err := parseRequest(q)
	if err != nil || !reflect.DeepEqual(got, req) {
		t.Fatalf("round trip of type %d: %+v, %v; want %+v", p.typ, got, err, req)
	}
}
