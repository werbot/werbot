package tenancy

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// The own recording bucket: both organizations have one, no request names an
// organization, and A reads, changes and removes only its own.
func init() {
	Case("/werbot.v1.OrgStorageService/GetStorage", spec{seed: ownBucket, answer: func(t testing.TB, e Env, body string) {
		assert.Contains(t, body, bucketOf(e.A), "control: A's bucket")
		assert.NotContains(t, body, bucketOf(e.B))
	}}.run)
	Case("/werbot.v1.OrgStorageService/SetStorage", setStorage)
	Case("/werbot.v1.OrgStorageService/DeleteStorage", func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		ownBucket(t, e, e.A, false)
		ownBucket(t, e, e.B, true)
		before := Digest(t, e.Srv.Pool, e.B.ID)
		p := probe{caller: e.A, user: e.A.Owner}
		require.NoError(t, call(t, e.Srv, p, m, request(t, m, "", nil)).err)
		assert.Empty(t, endpointOf(t, e, e.A), "control: A's settings are gone")
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(call(t, e.Srv, p, m, request(t, m, "", nil)).err), "B's are not A's next ones")
		assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
	})
}

func bucketOf(tn werbottest.Tenant) string { return "bucket-" + tn.ID.String() }

// ownBucket gives tn an own bucket at a host nobody serves.
func ownBucket(t testing.TB, e Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
	t.Helper()
	_, err := e.Srv.Pool.Exec(t.Context(), `INSERT INTO org_storage (org_id, endpoint, bucket, access_key, secret_ciphertext, secret_key_id, verified_at)
		VALUES ($1, 'https://s3.example.test', $2, 'AK', '\x01', 'org:00000000', now()) ON CONFLICT DO NOTHING`, tn.ID, bucketOf(tn))
	require.NoError(t, err)
	return nil
}

func endpointOf(t testing.TB, e Env, tn werbottest.Tenant) (endpoint string) {
	t.Helper()
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), "SELECT coalesce(max(endpoint), '') FROM org_storage WHERE org_id = $1", tn.ID).Scan(&endpoint))
	return endpoint
}

// setStorage: A names the bucket of B. The server sends nothing to an address of
// its own network, so the check fails and neither A nor B changes; without a
// secret the stored one of B is not used either.
func setStorage(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	ownBucket(t, e, e.B, true)
	before := Digest(t, e.Srv.Pool, e.B.ID)
	set := func(endpoint, secret string) error {
		return call(t, e.Srv, probe{caller: e.A, user: e.A.Owner}, m, request(t, m, `{"endpoint": "`+endpoint+`", "bucket": "`+bucketOf(e.B)+
			`", "accessKey": "AK", "secretAccessKey": "`+secret+`"}`, nil)).err
	}
	assert.EqualError(t, set("https://127.0.0.1:1", "secret"), "invalid_argument: storage check failed: put: address not allowed", "control: the request is valid")
	err := set("https://s3.example.test", "")
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "secret_access_key: required")
	assert.Empty(t, endpointOf(t, e, e.A))
	assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
}
