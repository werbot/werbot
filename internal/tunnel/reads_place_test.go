package tunnel

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// The place is free before the start is recorded: whoever waits there, for a place of the
// starts, an agent slot or a lock, holds up no read, not even one of the same person.
func TestReadsPlaceFreeBeforeStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		require.NoError(t, r.signIn(t, r.a, annKey))
		free := hold(&r.atStart, 40, func(int) { _ = r.session(t, r.a, r.ann) })
		assert.Empty(t, r.starts, "all wait for their start")
		assert.Equal(t, 40, r.reveals)
		atOnce(t, "ann signs in", func() error { return r.signIn(t, r.a, annKey) })
		atOnce(t, "ann starts", func() error { return r.session(t, r.a, r.ann) })
		free()
		assert.Len(t, r.starts, 41)
	})
}

// A credential that comes from a system outside is asked for without a place, any other one
// in it: a system that does not answer holds up no other start.
func TestReadsPlaceFreeForOutside(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		r.ownedType = "mcp" // fake.AsksOutside
		free := hold(&r.atReveal, 40, func(int) { _ = r.session(t, r.a, r.ann) })
		r.ownedType = "ssh"
		atOnce(t, "ann starts", func() error { return r.session(t, r.a, r.ann) })
		free()
		assert.Len(t, r.starts, 41)
		free = hold(&r.atReveal, 40, func(int) { _ = r.session(t, r.a, r.ann) })
		r.busy(t, "beside reads in the database", func() error { return r.session(t, r.a, r.ann) })
		free()
	})
}

// Every read of a sign-in and of a start happens in the place of its person.
func TestReadsAllInPlace(t *testing.T) {
	signIn := func(t *testing.T, r *readsRig) error { return r.signIn(t, r.a, annKey) }
	start := func(t *testing.T, r *readsRig) error { return r.session(t, r.a, r.ann) }
	for name, tc := range map[string]struct {
		gate func(*readsRig) *chan struct{}
		call func(*testing.T, *readsRig) error
	}{
		"clock":            {func(r *readsRig) *chan struct{} { return &r.atClock }, signIn},
		"key":              {func(r *readsRig) *chan struct{} { return &r.atRead }, signIn},
		"second factor":    {func(r *readsRig) *chan struct{} { return &r.atMFA }, signIn},
		"resource":         {func(r *readsRig) *chan struct{} { return &r.atRead }, start},
		"modules":          {func(r *readsRig) *chan struct{} { return &r.atModules }, start},
		"credential":       {func(r *readsRig) *chan struct{} { return &r.atReveal }, start},
		"admin credential": {func(r *readsRig) *chan struct{} { return &r.atAdmin }, start},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newReadsRig()
				require.NoError(t, signIn(t, r))
				free := hold(tc.gate(r), 2, func(int) { _ = tc.call(t, r) })
				r.busy(t, "ann", func() error { return tc.call(t, r) })
				free()
			})
		})
	}
}

// A refusal writes no line of the level Error: a flood would write one for each call.
func TestReadsRefusalIsQuiet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		r := newReadsRig(func(d *Deps) { d.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
		free := hold(&r.atRead, 2, func(int) { _ = r.session(t, r.a, r.ann) })
		r.busy(t, "ann", func() error { return r.session(t, r.a, r.ann) })
		free()
		assert.NotContains(t, log.String(), "level=ERROR")
	})
}

// Each way out of the reads gives the place back.
func TestReadsPlaceAfterErrors(t *testing.T) {
	broken := errors.New("broken")
	req := &reqFake{}
	set := func(required, admin []string, err, secretErr error) {
		req.required, req.admin, req.err, req.secretErr = required, admin, err, secretErr
	}
	for name, tc := range map[string]struct {
		breaks func(r *readsRig)
		signIn bool
	}{
		"unknown key":          {signIn: true, breaks: func(r *readsRig) { delete(r.users, "fp:"+annKey) }},
		"resource of others":   {breaks: func(r *readsRig) { r.owned = false }},
		"module check":         {breaks: func(*readsRig) { set(nil, nil, broken, nil) }},
		"module is missing":    {breaks: func(*readsRig) { set([]string{"m"}, nil, nil, nil) }},
		"credential":           {breaks: func(r *readsRig) { r.revealErr = apperr.ErrFailedPrecondition }},
		"credential, outside":  {breaks: func(r *readsRig) { r.ownedType, r.revealErr = "mcp", broken }},
		"admin credential":     {breaks: func(*readsRig) { set(nil, []string{"here"}, nil, broken) }},
		"a panic in the reads": {breaks: func(r *readsRig) { r.h.d.Resources = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				*req = reqFake{running: []string{"here"}}
				r := newReadsRig(func(d *Deps) { d.Requirements = req })
				call := func() error { return r.session(t, r.a, r.ann) }
				if tc.signIn {
					call = func() error { return r.signIn(t, r.a, annKey) }
				}
				require.NoError(t, call(), "control")
				resources := r.h.d.Resources
				tc.breaks(r)
				for range 10 { // more than all places
					func() {
						defer func() { _ = recover() }()
						assert.Error(t, call())
					}()
				}
				*req = reqFake{}
				r.owned, r.ownedType, r.revealErr, r.h.d.Resources = true, "ssh", nil, resources
				r.users["fp:"+annKey] = User{ID: r.ann}
				atOnce(t, "afterwards", call)
			})
		})
	}
}

// remember keeps at most maxSignIns keys.
func TestReadsForgetsKeys(t *testing.T) {
	r, org := newReads(nil), uuid.New()
	for range maxSignIns {
		r.signIns[uuid.New()] = uuid.Nil
	}
	r.remember(org, uuid.New(), uuid.New())
	assert.Len(t, r.signIns, maxSignIns)
}
