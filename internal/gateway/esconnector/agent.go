package esconnector

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// limitError is a reply past the bound of the session's replies: the
// agent's max_result_bytes, or maxBody for a masked person (Ruling G8).
type limitError int64

func (e limitError) Error() string {
	return "werbot: result exceeds " + strconv.FormatInt(int64(e), 10) + " bytes"
}

// errEncoded is a reply a masked session cannot read to mask.
var errEncoded = errors.New("elasticsearch: an encoded reply cannot be masked")

// bound is the longest reply of the session: the smallest of the agent's
// limit, maxBody when masked and dbproxy.MaxFilterBuffer under an output
// filter (Ruling C17); -1 for none (a person without masking or filter:
// the reply streams through).
func (c *session) bound() int64 {
	b := int64(-1)
	if c.h.Filter != nil {
		b = dbproxy.MaxFilterBuffer
	}
	if c.h.Mask != nil {
		b = maxBody
	}
	if c.h.Limits != nil && (b < 0 || c.h.Limits.MaxResultBytes < b) {
		b = c.h.Limits.MaxResultBytes
	}
	return b
}

// response passes the database's reply on: without the gateway's mark
// (Ruling G9), refused when its length passes the session's bound, masked
// and filtered whole for a masked or filtered session (owner O5, Ruling
// C17), else counted as it streams (and
// cut at the bound). A reply to HEAD has no body to bound or mask. Its
// querylog line is written when its body closes.
func (x *exchange) response(res *http.Response) error {
	res.Header.Del(connes.MarkHeader)
	x.status = res.StatusCode
	limit := x.c.bound()
	head := res.Request.Method == http.MethodHead
	if limit >= 0 && res.ContentLength > limit && !head {
		return x.c.over(limit)
	}
	if (x.c.h.Mask != nil || x.c.h.Filter != nil) && !head {
		if err := x.mask(res, limit); err != nil {
			return err
		}
	}
	res.Body = &replyBody{rc: res.Body, x: x, max: limit}
	return nil
}

// mask replaces the body of res by its bytes masked, then filtered
// (filtered); a reply past limit, before or after, is refused (over).
func (x *exchange) mask(res *http.Response, limit int64) error {
	if ce := res.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
		return x.refused(res, x.c.encoded(ce))
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > limit { // never a cut reply as a whole one: masking may shrink it
		return x.c.over(limit)
	}
	if x.c.h.Mask != nil {
		b = x.c.h.Mask(b)
	}
	if b, err = x.c.filtered(res.Header.Get("Content-Type"), b); err != nil {
		return x.refused(res, err)
	}
	if int64(len(b)) > limit {
		return x.c.over(limit)
	}
	_ = res.Body.Close()
	setBody(res, b)
	return nil
}

// replyBody counts the bytes of a reply as the client gets them; past max
// (≥ 0) a read fails, which cuts the reply. Close writes the querylog line.
type replyBody struct {
	rc  io.ReadCloser
	x   *exchange
	n   int64
	max int64
	cut bool
}

func (b *replyBody) Read(p []byte) (int, error) {
	if b.max >= 0 && b.n >= b.max {
		var one [1]byte
		if n, err := b.rc.Read(one[:]); n == 0 {
			return 0, err
		}
		b.cut = true
		return 0, limitError(b.max)
	}
	if b.max >= 0 {
		p = p[:min(int64(len(p)), b.max-b.n)]
	}
	n, err := b.rc.Read(p)
	b.n += int64(n)
	return n, err
}

func (b *replyBody) Close() error {
	err := b.rc.Close()
	msg := ""
	if b.cut {
		msg = limitError(b.max).Error()
	}
	b.x.log(b.n, msg)
	return err
}

// writeAuth is the Authorization of an agent's approved write: the
// resource's username with the credential the approval releases for
// exactly ApprovalText(op) (Ruling G2). false: the credential is not
// released.
func (c *session) writeAuth(ctx context.Context, op dbproxy.Op, v dbproxy.Verdict) (string, bool) {
	if c.h.WriteCredential == nil {
		return "", false
	}
	sec, err := c.h.WriteCredential(ctx, v.ApprovalID, sha256.Sum256([]byte(dbproxy.ApprovalText(op))))
	if err != nil {
		return "", false
	}
	auth, err := authHeader(c.cfg.GetUsername(), sec)
	return auth, err == nil
}
