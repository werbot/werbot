package policy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/scanner"

	"github.com/cedar-policy/cedar-go"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/policy/dbq"
)

// Bounds of a custom Cedar text, and of the enabled texts of an organization together.
// Every check of access compiles them all and evaluates each condition: policies, bytes
// and tokens bound the time and memory of one check, the bytes of the patterns after
// "like" the time a long command takes (pattern times text).
const (
	maxCustomPolicies    = 100
	maxCustomPolicyBytes = 64 << 10
	maxCustomTokens      = 5000
	maxCustomLikeBytes   = 4 << 10
)

// errCustomTooLarge refuses a text, or the sum of the enabled ones, above the bounds.
var errCustomTooLarge = errors.New("custom policy is too large")

// customSize is what the bounds limit.
type customSize struct{ policies, bytes, tokens, likeBytes int }

func (c customSize) plus(d customSize) customSize {
	return customSize{c.policies + d.policies, c.bytes + d.bytes, c.tokens + d.tokens, c.likeBytes + d.likeBytes}
}

// check names the first bound that c is above.
func (c customSize) check() error {
	for _, b := range []struct {
		n, most int
		what    string
	}{
		{c.policies, maxCustomPolicies, "policies"},
		{c.bytes, maxCustomPolicyBytes, "bytes"},
		{c.tokens, maxCustomTokens, "Cedar tokens (names, values, operators and brackets)"},
		{c.likeBytes, maxCustomLikeBytes, `bytes of "like" patterns`},
	} {
		if b.n > b.most {
			return fmt.Errorf("%w: at most %d %s", errCustomTooLarge, b.most, b.what)
		}
	}
	return nil
}

// parseCustom parses a text of at most maxCustomPolicyBytes and measures it.
func parseCustom(text string) (cedar.PolicyList, customSize, error) {
	size := customSize{bytes: len(text)}
	if err := size.check(); err != nil {
		return nil, size, err
	}
	list, err := cedar.NewPolicyListFromBytes("custom", []byte(text))
	if err != nil {
		return nil, size, err
	}
	size.policies = len(list)
	for _, p := range list {
		tokens, likeBytes := countTokens(string(p.MarshalCedar()))
		size.tokens += tokens
		size.likeBytes += likeBytes
	}
	return list, size, nil
}

// countTokens counts the tokens of text, which cedar-go has written (no comment, no line
// break in a string), and the bytes of the patterns after "like" in it.
func countTokens(text string) (tokens, likeBytes int) {
	var s scanner.Scanner
	s.Init(strings.NewReader(text))
	s.Mode = scanner.ScanIdents | scanner.ScanInts | scanner.ScanStrings
	s.Error = func(*scanner.Scanner, string) {} // an escape that Go does not know
	like := false
	for t := s.Scan(); t != scanner.EOF; t = s.Scan() {
		tokens++
		if like && t == scanner.String {
			likeBytes += len(s.TokenText()) - len(`""`)
		}
		like = t == scanner.Ident && s.TokenText() == "like"
	}
	return tokens, likeBytes
}

// customRoom refuses text as the policy id beside the other enabled ones when all of them
// together are above the bounds of one text.
func customRoom(enabled []SnapshotCustomPolicy, id uuid.UUID, text string) error {
	var sum customSize
	for _, c := range append(slices.Clone(enabled), SnapshotCustomPolicy{Cedar: text}) {
		if c.ID == id && id != uuid.Nil {
			continue
		}
		_, size, err := parseCustom(c.Cedar)
		if err == nil {
			sum = sum.plus(size)
			err = sum.check()
		}
		if errors.Is(err, errCustomTooLarge) {
			return fmt.Errorf("no room for this text beside the enabled custom policies of the organization, which count together "+
				"(disabled ones do not): %w", err)
		}
		if err != nil {
			return fmt.Errorf("custom policy %s: %w", c.ID, err)
		}
	}
	return nil
}

// checkCustomRoom is customRoom of in as the policy id (uuid.Nil: a new one) in orgID;
// other writes that enable a text wait until the transaction ends. A disabled one needs no room.
func checkCustomRoom(ctx context.Context, st *dbq.Queries, orgID, id uuid.UUID, in CustomPolicyInput) error {
	if !in.Enabled {
		return nil
	}
	if err := st.LockCustomPolicies(ctx, orgID); err != nil {
		return err
	}
	rows, err := st.ListEnabledCustomPolicies(ctx, orgID)
	if err != nil {
		return err
	}
	if err := customRoom(snapshotCustom(rows), id, in.Cedar); err != nil {
		return fmt.Errorf("%w: %w", err, apperr.ErrFailedPrecondition)
	}
	return nil
}

// snapshotCustom are rows as the snapshot has them.
func snapshotCustom(rows []dbq.ListEnabledCustomPoliciesRow) (out []SnapshotCustomPolicy) {
	for _, c := range rows {
		out = append(out, SnapshotCustomPolicy(c))
	}
	return out
}
