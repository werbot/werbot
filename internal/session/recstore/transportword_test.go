package recstore

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/safehttp"
)

// unreachable fails each request with err before it is sent.
type unreachable struct {
	err   error
	asked int
}

func (u *unreachable) RoundTrip(*http.Request) (*http.Response, error) {
	u.asked++
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: u.err}
}

// TestTransportWordHidesNetwork: the owner of a bucket does not learn whether a name is
// missing, cannot be looked up or stands for an address inside the network: all have the
// same error after the same number of attempts. The log of the installation's bucket keeps the cause.
func TestTransportWordHidesNetwork(t *testing.T) {
	org, sess := uuid.New(), uuid.New()
	var texts []string
	for cause, err := range map[string]error{
		"server misbehaving":        &net.DNSError{Err: "server misbehaving", Name: "db.internal.example.test", IsTemporary: true},
		"no such host":              &net.DNSError{Err: "no such host", Name: "db.internal.example.test", IsNotFound: true},
		"address 10.0.0.1 is not a": fmt.Errorf("address 10.0.0.1 %w", safehttp.ErrAddressNotAllowed),
	} {
		assert.Equal(t, "address not usable", transportWord(err), cause)
		u := &unreachable{err: err}
		own, openErr := NewS3(t.Context(), config.RecordingsS3{Endpoint: "https://db.internal.example.test", Bucket: "b", Region: "r", AccessKey: "k", SecretKey: "s"},
			&http.Client{Transport: u}, nil)
		require.NoError(t, openErr)
		_, putErr := own.Put(t.Context(), org, sess, 0, []byte("x"))
		require.Error(t, putErr)
		texts = append(texts, putErr.Error())
		assert.Equal(t, 1, u.asked, cause)

		var logs bytes.Buffer
		installation := &S3{log: slog.New(slog.NewTextHandler(&logs, nil))}
		assert.Equal(t, "address not usable", installation.codeOnly(err).Error())
		assert.Contains(t, logs.String(), cause)
	}
	assert.Len(t, slices.Compact(texts), 1)
}
