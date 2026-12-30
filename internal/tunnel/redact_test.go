package tunnel

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// The secrets of the app calls (login code, state, access token, app token,
// its hash, the pool's key) are marked debug_redact; their other fields
// are not. google.golang.org/protobuf (v1.36) does not redact them in
// prototext or %v output: the mark is for tools that honour it.
func TestAppMessagesRedactSecrets(t *testing.T) {
	for _, c := range []struct {
		msg           proto.Message
		secret, plain []string
	}{
		{&gatewayv1.RedeemAppCodeRequest{}, []string{"code", "access_token", "state"}, []string{"resource_id", "client_ip"}},
		{&gatewayv1.RedeemAppCodeResponse{}, []string{"token"}, []string{"session_id", "expires_at"}},
		{&gatewayv1.CheckAppSessionRequest{}, []string{"token_hash"}, []string{"client_ip"}},
		{&gatewayv1.GetGatewayTLSCertResponse{}, []string{"key_pem"}, []string{"cert_pem", "domain", "web_url"}},
	} {
		fields := c.msg.ProtoReflect().Descriptor().Fields()
		redacted := func(name string) bool {
			o, _ := fields.ByName(protoreflect.Name(name)).Options().(*descriptorpb.FieldOptions)
			return o.GetDebugRedact()
		}
		for _, f := range c.secret {
			assert.True(t, redacted(f), "%T.%s is a secret", c.msg, f)
		}
		for _, f := range c.plain {
			assert.False(t, redacted(f), "%T.%s is not a secret", c.msg, f)
		}
	}
}
