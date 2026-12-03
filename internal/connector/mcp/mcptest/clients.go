package mcptest

import (
	"encoding/json"
	"net/http"
	"slices"
)

// register registers a client dynamically (RFC 7591) and keeps its
// redirect URIs for /authorize.
func (a *AuthServer) register(w http.ResponseWriter, r *http.Request) {
	c := a.config()
	var meta struct {
		RedirectURIs []string `json:"redirect_uris"`
	}
	switch {
	case c.RegRedirect && r.URL.Path == "/register":
		http.Redirect(w, r, "/copy/register", http.StatusTemporaryRedirect)
		return
	case c.DCRStatus != 0:
		http.Error(w, BodyMarker, c.DCRStatus)
		return
	case json.NewDecoder(r.Body).Decode(&meta) != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	id := random("dcr-")
	out := map[string]any{"client_id": id, "redirect_uris": append([]string{}, meta.RedirectURIs...)}
	if c.DCRSecret {
		out["client_secret"] = random("sec-")
	}
	a.mu.Lock()
	a.clients[id] = meta.RedirectURIs
	a.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

// registered returns the redirect URI registered for clientID that equals
// uri: one sent at its dynamic registration, else one of RedirectURIs.
// The answer is the registered value, never uri itself.
func (a *AuthServer) registered(clientID, uri string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	uris, ok := a.clients[clientID]
	if !ok { // any other client_id is accepted: a test server, unlike a real AS
		uris = a.cfg.RedirectURIs
	}
	i := slices.Index(uris, uri)
	if i < 0 {
		return "", false
	}
	return uris[i], true
}
