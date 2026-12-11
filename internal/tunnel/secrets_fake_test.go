package tunnel

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// storeCall is one AuthSecret or WorkloadJWT call.
type storeCall struct {
	g     Gateway
	store uuid.UUID
}

// storesFake answers the secret store calls with secret, jwt, exp and err
// and records them.
type storesFake struct {
	mu     sync.Mutex
	secret string
	jwt    string
	exp    time.Time
	err    error
	cert   []byte
	auths  []storeCall
	jwts   []storeCall
	certs  []storeCall
	csrs   [][]byte
}

func (s *storesFake) AuthSecret(_ context.Context, g Gateway, storeID uuid.UUID) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auths = append(s.auths, storeCall{g, storeID})
	return s.secret, s.err
}

func (s *storesFake) WorkloadJWT(_ context.Context, g Gateway, storeID uuid.UUID) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jwts = append(s.jwts, storeCall{g, storeID})
	return s.jwt, s.exp, s.err
}

func (s *storesFake) WorkloadCert(_ context.Context, g Gateway, storeID uuid.UUID, csrDER []byte) ([]byte, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.certs = append(s.certs, storeCall{g, storeID})
	s.csrs = append(s.csrs, csrDER)
	return s.cert, s.exp, s.err
}
