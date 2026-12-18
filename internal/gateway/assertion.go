package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	// assertionRefresh is how long before exp an assertion is fetched again.
	assertionRefresh = time.Minute
	// assertionTimeout bounds one fetch.
	assertionTimeout = 10 * time.Second
)

var errAssertion = errors.New("gateway: no usable assertion")

// NewAssertion is the assertion of one session for httpproxy.Config: the JWT
// fetch (SessionHooks.Assertion) returns, kept until a minute before its exp.
// A failed fetch leaves the old value in use until exp, then the call fails.
// A value that is no JWT with an exp is refused. Errors never carry the token.
func NewAssertion(fetch func(ctx context.Context) (Secret, error)) func() (string, error) {
	var mu sync.Mutex
	var token string
	var exp time.Time
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if token != "" && now.Before(exp.Add(-assertionRefresh)) {
			return token, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), assertionTimeout)
		defer cancel()
		sec, err := fetch(ctx)
		if t, e, ok := jwtExp(sec.Value); err == nil && ok {
			token, exp = t, e
		} else if token == "" || !now.Before(exp) {
			return "", errAssertion
		}
		return token, nil
	}
}

// jwtExp is the token v and its exp claim; false when v is no JWT with one.
func jwtExp(v []byte) (token string, exp time.Time, ok bool) {
	parts := strings.Split(string(v), ".")
	if len(parts) != 3 {
		return "", time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", time.Time{}, false
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Exp == 0 {
		return "", time.Time{}, false
	}
	return string(v), time.Unix(c.Exp, 0), true
}
