package inventory

import "bytes"

// IsSystemToken reports whether token is the last one that CreateSystemJoinToken of g
// issued, the one the embedded gateway of this process has. It says nothing about
// whether the token still enrolls. A token of a user in the pool "local" is none.
func (g *Gateways) IsSystemToken(token string) bool {
	hash, _, ok := parseJoinToken(token)
	last := g.systemToken.Load()
	return ok && last != nil && bytes.Equal(hash, *last)
}

func (g *Gateways) keepSystemToken(token string) {
	if hash, _, ok := parseJoinToken(token); ok {
		g.systemToken.Store(&hash)
	}
}
