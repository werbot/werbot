//go:build !windows

package main

import (
	"context"
	"io"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/gateway"
)

// compat37 uses the PII masking hooks of stage 37: output filters, their
// session filters and text maskers.
func init() {
	sdk.Register(sdk.Module{Name: "compat37", Features: []sdk.Feature{sdk.FeaturePIIMasking},
		Init: initServer37, InitGateway: initGateway37})
}

func initServer37(_ context.Context, h sdk.Host) error {
	h.AddTextMasker(func(_ context.Context, _ uuid.UUID, text string) (string, error) { return text, nil })
	return nil
}

func initGateway37(_ context.Context, h sdk.GatewayHost) error {
	h.AddOutputFilter(outputFilter{})
	return nil
}

// outputFilter filters terminal sessions with an identity filter.
type outputFilter struct{}

func (outputFilter) Feature() sdk.Feature { return sdk.FeaturePIIMasking }

func (outputFilter) Session(_ context.Context, s gateway.Session) (sdk.SessionFilter, error) {
	if s.Kind != gateway.KindTerminal {
		return nil, nil
	}
	return sessionFilter{}, nil
}

// sessionFilter changes nothing.
type sessionFilter struct{}

func (sessionFilter) Stream(dst io.Writer) io.WriteCloser { return nopCloser{dst} }
func (sessionFilter) Cell(_ string, v []byte) []byte      { return v }
func (sessionFilter) JSON(v []byte) ([]byte, error)       { return v, nil }

// nopCloser is a writer with a Close that flushes nothing.
type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }
