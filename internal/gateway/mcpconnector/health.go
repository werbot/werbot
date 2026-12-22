package mcpconnector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/werbot/werbot/internal/gateway"
)

// discover is the request a probe sends.
const discover = `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`

// Probe checks that the upstream of r serves MCP: it POSTs server/discover
// through dial, without a credential. A 2xx or an answer that only refuses
// the unauthenticated request (400, 401, 403, 405) means alive; 404 is
// "mcp endpoint not found"; any other status is "upstream answered <code>".
// The error is without the request URL.
func (*Connector) Probe(ctx context.Context, r gateway.Resource, dial dialFunc) (err error) {
	defer func() { err = withoutURL(err) }()
	cfg, err := resourceConfig(r)
	if err != nil {
		return err
	}
	client, err := newClient(dial, cfg)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.GetUrl(), strings.NewReader(discover))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", HeaderCheckFrom)
	req.Header.Set("Mcp-Method", "server/discover")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	switch code := res.StatusCode; {
	case code >= 200 && code < 300, code == http.StatusBadRequest, code == http.StatusUnauthorized,
		code == http.StatusForbidden, code == http.StatusMethodNotAllowed:
		return nil
	case code == http.StatusNotFound:
		return errors.New("mcp endpoint not found")
	default:
		return fmt.Errorf("upstream answered %d", code)
	}
}
