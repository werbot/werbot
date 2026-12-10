package app

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// The module tfilter is registered for every test of this package (a test
// stand-in of the EE pii module; no production hook). Its output filter
// (pii_masking) filters the sessions of resources named "filtered…" with a
// filter that changes nothing; tfilterAsked counts its Session calls.
var tfilterAsked atomic.Int64

const tfilterPrefix = "filtered"

func init() {
	sdk.Register(sdk.Module{Name: "tfilter", Features: []sdk.Feature{sdk.FeaturePIIMasking},
		Init:        func(context.Context, sdk.Host) error { return nil },
		InitGateway: func(_ context.Context, h sdk.GatewayHost) error { h.AddOutputFilter(testFilter{}); return nil }})
}

// testFilter is the output filter of the module tfilter.
type testFilter struct{}

func (testFilter) Feature() sdk.Feature { return sdk.FeaturePIIMasking }

func (testFilter) Session(_ context.Context, s sdkgw.Session) (sdk.SessionFilter, error) {
	tfilterAsked.Add(1)
	if !strings.HasPrefix(s.Resource.Name, tfilterPrefix) {
		return nil, nil
	}
	return sameFilter{}, nil
}

// sameFilter is a SessionFilter that changes nothing.
type sameFilter struct{}

func (sameFilter) Stream(dst io.Writer) io.WriteCloser { return nopWriteCloser{dst} }
func (sameFilter) Cell(_ string, v []byte) []byte      { return v }
func (sameFilter) JSON(v []byte) ([]byte, error)       { return v, nil }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// TestE2EOutputFilterNeedsLicense: a module's output filter, added through
// InitGateway of the embedded gateway, is never asked while pii_masking is
// not licensed, and its sessions are not filtered (not restricted); once
// licensed it applies and restricts them.
func TestE2EOutputFilterNeedsLicense(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	s := embeddedStack(t, pool, dbURL, true)
	s.target = sshtest.StartTarget(t, "target-secret", nil)
	local := uuid.MustParse(localPool(t, s.api.gws, 1, 15*time.Second).GetId())
	host, port := hostPort(t, s.target.Addr)
	s.createResource(t, local, tfilterPrefix, "ssh", &sshv1.Config{Host: host, Port: port, Login: "root"}, s.target.Password, true)
	s.resourceReady(t, tfilterPrefix)

	asked := tfilterAsked.Load()
	out, code := s.exec(t, s.gwSSH, "alice+"+tfilterPrefix, "echo hi")
	require.Equal(t, []any{"hi\n", 0}, []any{out, code}, "positive control: the session runs")
	out, _ = s.exec(t, s.gwSSH, "alice+"+tfilterPrefix, "scp -t /tmp")
	assert.NotEqual(t, noTransfer, out, "not licensed: not filtered, so not restricted")
	assert.Equal(t, asked, tfilterAsked.Load(), "not licensed: the module is never asked")

	storeLicense(t, pool, []string{string(sdk.FeaturePIIMasking)}, time.Now().AddDate(1, 0, 0))
	require.Eventually(t, func() bool {
		out, _ := s.exec(t, s.gwSSH, "alice+"+tfilterPrefix, "scp -t /tmp")
		return out == noTransfer
	}, licenseWait+settle, 200*time.Millisecond, "licensed: the filter applies and restricts the session")
	assert.Greater(t, tfilterAsked.Load(), asked)
}
