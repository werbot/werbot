package rpcid

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/werbot/werbot/internal/platform/apperr"
)

func TestParseAndStrings(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	ids, err := Parse([]string{a.String(), b.String()})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{a, b}, ids)
	assert.Equal(t, []string{a.String(), b.String()}, Strings(ids))

	ids, err = Parse(nil)
	require.NoError(t, err)
	assert.Nil(t, ids)
	assert.Nil(t, Strings(nil))

	_, err = Parse([]string{a.String(), "nope"})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.Contains(t, err.Error(), `"nope"`)
}

func TestOneOptionalString(t *testing.T) {
	a := uuid.New()
	id, err := One(a.String())
	require.NoError(t, err)
	assert.Equal(t, a, id)
	_, err = One("nope")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)

	opt, err := Optional("")
	require.NoError(t, err)
	assert.Nil(t, opt)
	opt, err = Optional(a.String())
	require.NoError(t, err)
	assert.Equal(t, &a, opt)
	_, err = Optional("nope")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)

	assert.Empty(t, String(nil))
	assert.Equal(t, a.String(), String(&a))
}

func TestOptionalTime(t *testing.T) {
	at, err := OptionalTime(nil)
	require.NoError(t, err)
	assert.Nil(t, at)
	now := time.Now().UTC()
	at, err = OptionalTime(timestamppb.New(now))
	require.NoError(t, err)
	assert.Equal(t, &now, at)
	_, err = OptionalTime(&timestamppb.Timestamp{Nanos: -1})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.True(t, strings.HasPrefix(err.Error(), "invalid timestamp: "), err)
}
