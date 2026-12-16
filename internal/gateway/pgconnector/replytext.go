package pgconnector

import (
	"strings"

	"github.com/jackc/pgx/v5/pgproto3"
)

// masks reports whether the session's replies are filtered or masked.
func (d *dbSide) masks() bool { return d.lim.textFn() != nil }

// texts passes a reply text or COPY data through the mask, then the filter
// (column ""): the filter never sees a secret the mask removes (Ruling T3-b).
func (l *limiter) texts(b []byte) ([]byte, error) {
	if l.mask != nil {
		b = l.mask(b)
	}
	if l.filter == nil {
		return b, nil
	}
	return l.filter.Cell("", b)
}

// textFn is texts when the session filters or masks; nil otherwise.
func (l *limiter) textFn() func([]byte) ([]byte, error) {
	if l == nil || (l.mask == nil && l.filter == nil) {
		return nil
	}
	return l.texts
}

// text forwards a reply that carries texts (see replyText) read whole
// within maxParsed; a longer one ends the session. The queue sees the
// database's reply.
func (d *dbSide) text(typ byte, n int) error {
	if n > maxParsed {
		_, _ = d.w.Write(limitMessage(errTooLarge))
		return errTooLarge
	}
	body, err := d.read(n)
	if err != nil {
		return err
	}
	out, err := replyText(nil, typ, body, d.lim.textFn())
	if err != nil {
		return err
	}
	if _, err := d.w.Write(out); err != nil {
		return err
	}
	d.reply(typ, body)
	return nil
}

// replyText appends to b the reply typ with body as the client may read it:
// nothing for a database notice in the gateway's name (gatewayPrefix); with
// mask set, the message, detail, hint, context (Where) and internal query of an ErrorResponse or
// NoticeResponse, the payload of a NotificationResponse and the result of a
// FunctionCallResponse passed through mask; any other reply as it is. An
// error of mask is the error.
func replyText(b []byte, typ byte, body []byte, mask func([]byte) ([]byte, error)) ([]byte, error) {
	switch {
	case typ == 'E' || typ == 'N':
		return errorText(b, typ, body, mask)
	case mask == nil:
	case typ == 'A':
		var m pgproto3.NotificationResponse
		if m.Decode(body) != nil {
			return nil, errMalformed
		}
		var err error
		if m.Payload, err = maskText(mask, m.Payload); err != nil {
			return nil, err
		}
		return m.Encode(b)
	case typ == 'V':
		return functionText(b, body, mask)
	}
	return append(appendHeader(b, typ, len(body)), body...), nil
}

// functionText is replyText of a FunctionCallResponse: its result through mask.
func functionText(b, body []byte, mask func([]byte) ([]byte, error)) ([]byte, error) {
	var m pgproto3.FunctionCallResponse
	if m.Decode(body) != nil {
		return nil, errMalformed
	}
	if m.Result != nil {
		var err error
		if m.Result, err = mask(m.Result); err != nil {
			return nil, err
		}
	}
	return m.Encode(b)
}

// errorText is replyText of an ErrorResponse or NoticeResponse.
func errorText(b []byte, typ byte, body []byte, mask func([]byte) ([]byte, error)) ([]byte, error) {
	var e pgproto3.ErrorResponse
	if e.Decode(body) != nil {
		return nil, errMalformed
	}
	switch {
	case typ == 'N' && strings.HasPrefix(e.Message, gatewayPrefix):
		return b, nil
	case mask == nil:
		return append(appendHeader(b, typ, len(body)), body...), nil
	}
	for _, s := range []*string{&e.Message, &e.Detail, &e.Hint, &e.Where, &e.InternalQuery} {
		var err error
		if *s, err = maskText(mask, *s); err != nil {
			return nil, err
		}
	}
	if typ == 'N' {
		return (*pgproto3.NoticeResponse)(&e).Encode(b)
	}
	return e.Encode(b)
}

// maskText is s passed through mask.
func maskText(mask func([]byte) ([]byte, error), s string) (string, error) {
	if s == "" {
		return s, nil
	}
	out, err := mask([]byte(s))
	return string(out), err
}
