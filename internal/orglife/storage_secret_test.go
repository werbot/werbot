package orglife

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

func setRequest(in StorageSettings, secret string) *connect.Request[werbotv1.SetStorageRequest] {
	return connect.NewRequest(&werbotv1.SetStorageRequest{Endpoint: in.Endpoint, Bucket: in.Bucket, Prefix: in.Prefix, Region: in.Region,
		AccessKey: in.AccessKey, SecretAccessKey: secret})
}

// TestStorageSecretNeverReturned: no answer, error, audit event or log line has
// the secret or text of the bucket, also when the bucket sends them back.
func TestStorageSecretNeverReturned(t *testing.T) {
	// Not parallel: it sets the default logger.
	r := newStoresRig(t)
	h := NewStorageHandler(r.storage)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	var shown []string
	show := func(m proto.Message, err error) {
		t.Helper()
		require.NoError(t, err)
		b, err := protojson.Marshal(m)
		require.NoError(t, err)
		shown = append(shown, string(b))
	}
	ctx := owner(t, r.a)
	set, err := h.SetStorage(ctx, setRequest(r.fake.settings(), testSecret))
	require.NoError(t, err)
	show(set.Msg, nil)
	assert.Contains(t, shown[0], "AKTEST", "control: the settings are shown")
	get, err := h.GetStorage(ctx, nil)
	require.NoError(t, err)
	show(get.Msg, nil)

	leaky := newOwnFake(t)
	const echo = "echo-of-the-bucket"
	leaky.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, "<Error><Code>%s %s</Code><Message>%s %s</Message></Error>", echo, testSecret, echo, testSecret)
		return true
	}
	_, err = h.SetStorage(ctx, setRequest(leaky.settings(), testSecret))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	shown = append(shown, fmt.Sprintf("%+v", err))
	r.stores.keys.Close()
	in := r.fake.settings()
	in.Prefix = "x/"
	for _, secret := range []string{testSecret, ""} { // the key cannot be read
		r.stores.keys.Forget(r.a.ID)
		_, err = h.SetStorage(ctx, setRequest(in, secret))
		require.Error(t, err)
		shown = append(shown, fmt.Sprintf("%+v", err))
	}
	del, err := h.DeleteStorage(ctx, nil)
	require.NoError(t, err)
	show(del.Msg, nil)
	shown = append(shown, one[string](t, r.rig, "SELECT string_agg(e::text, ' ') FROM audit_event e WHERE org_id = $1", r.a.ID), logs.String())
	assert.Contains(t, shown[len(shown)-2], "org_storage.delete", "control: the events are there")
	for _, s := range shown {
		assert.NotContains(t, s, testSecret)
		assert.NotContains(t, s, echo)
	}
}
