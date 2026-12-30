package connectcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// dialRelay opens the server's relay to the gateway at rawURL with hc, a
// RelayClient.
func dialRelay(ctx context.Context, rawURL string, hc *http.Client) (net.Conn, error) {
	c, err := openRelay(ctx, rawURL, hc)
	if err != nil {
		return nil, fmt.Errorf("relay %s: %w", rawURL, err)
	}
	return c, nil
}

func openRelay(ctx context.Context, rawURL string, hc *http.Client) (net.Conn, error) {
	if hc == nil {
		return nil, errors.New("not logged in; run werbot login")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	c, res, err := openWS(ctx, u, hc) //nolint:bodyclose // websocket.Dial owns the body
	if err != nil {
		return nil, relayRefusal(res, err)
	}
	return &relayConn{Conn: c, opened: time.Now()}, nil
}

// relayRefusal is what the user reads about a relay that did not open: res is
// the server's answer, nil without one.
func relayRefusal(res *http.Response, err error) error {
	if res != nil && res.StatusCode != http.StatusSwitchingProtocols {
		return errors.New(answerText(res))
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("the server did not answer in time")
	}
	return err
}

// relayAnswers are the texts for the statuses of the relay. 404 is the one
// answer for every pool the user cannot reach.
var relayAnswers = map[int]string{
	http.StatusUnauthorized:       "the server did not accept the login, it expired or was revoked; run werbot login (401)",
	http.StatusForbidden:          "the server requires a second factor; add one in the web UI and try again (403)",
	http.StatusNotFound:           "no access to this gateway through the server, its relay is off, or no gateway that supports the relay is online (404)",
	http.StatusTooManyRequests:    "too many relayed connections; try again later (429)",
	http.StatusServiceUnavailable: "the server cannot open the relay now; try again later (503)",
}

// planLimitBody is the body of the relay's 429 over the plan's limit.
const planLimitBody = "plan limit reached: relay_connections"

// heldText is the body of the relay's 503 while the server waits for the confirmation of
// its installation.
const heldText = "Werbot is waiting for its operator to confirm this installation, contact your administrator"

// answerText is the text for the status of res. The body is never part of it:
// it may repeat the request, token included.
func answerText(res *http.Response) string {
	text, ok := relayAnswers[res.StatusCode]
	switch res.StatusCode {
	case http.StatusForbidden:
		if bodyText(res) != "mfa enrollment required" {
			return "the server refused this login (403)" // an ended run, a frozen agent
		}
	case http.StatusServiceUnavailable:
		if bodyText(res) == heldText {
			return heldText
		}
	case http.StatusTooManyRequests:
		if bodyText(res) == planLimitBody {
			return "plan limit reached: relay connections of the organization"
		}
		if s, err := strconv.ParseUint(res.Header.Get("Retry-After"), 10, 32); err == nil {
			return fmt.Sprintf("too many connections; try again in %d seconds (429)", s)
		}
	}
	if !ok {
		return fmt.Sprintf("the server answered %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	}
	return text
}

// bodyText is the body of res to compare with a known one, never to show.
func bodyText(res *http.Response) string {
	b, _ := io.ReadAll(res.Body) // websocket.Dial kept at most 1 KiB of it
	return strings.TrimSpace(string(b))
}

// relayHostKeyAddr is the address the host key of the pool behind the relay at
// rawURL (its last segment is the pool's id) is known under, "" for any other
// URL. known_hosts leaves the port 22 out.
func relayHostKeyAddr(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	id, err := uuid.Parse(path.Base(u.Path))
	if err != nil {
		return ""
	}
	return net.JoinHostPort("werbot-relay-"+id.String(), "22")
}
