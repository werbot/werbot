package kubernetes

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"slices"
)

// MaxKubeconfig bounds a kubeconfig file.
const MaxKubeconfig = 64 << 10

var errNotValid = errors.New("kubeconfig is not valid")

// Auth is the credential of a kubeconfig: a bearer token, or a client
// certificate and its key.
type Auth struct {
	Token           string
	CertPEM, KeyPEM []byte
}

// configFile is what the gateway reads of a kubeconfig. The cluster section is
// not read: the address and the CA are those of the resource config.
type configFile struct {
	CurrentContext string `yaml:"current-context"`
	Contexts       []struct {
		Name    string `yaml:"name"`
		Context struct {
			User string `yaml:"user"`
		} `yaml:"context"`
	} `yaml:"contexts"`
	Users []struct {
		Name string     `yaml:"name"`
		User configUser `yaml:"user"`
	} `yaml:"users"`
}

type configUser struct {
	Token    string `yaml:"token"`
	CertData string `yaml:"client-certificate-data"` // base64 of the PEM
	KeyData  string `yaml:"client-key-data"`         // base64 of the PEM
	// Refused (see refused).
	Exec         any    `yaml:"exec"`
	AuthProvider any    `yaml:"auth-provider"`
	TokenFile    string `yaml:"tokenFile"`
	CertFile     string `yaml:"client-certificate"`
	KeyFile      string `yaml:"client-key"`
	Username     string `yaml:"username"`
	Password     string `yaml:"password"`
	As           any    `yaml:"as"`
	AsUID        any    `yaml:"as-uid"`
	AsGroups     any    `yaml:"as-groups"`
	AsUserExtra  any    `yaml:"as-user-extra"`
}

// ParseKubeconfig returns the credential of the current context of b, else of
// its only context. A user that needs a program, a file or basic auth, or acts
// as another, is refused, and so is a file that could be read in two ways. No
// error quotes the input.
func ParseKubeconfig(b []byte) (Auth, error) {
	if len(b) > MaxKubeconfig {
		return Auth{}, errors.New("kubeconfig is too large")
	}
	doc, err := document(b)
	if err != nil {
		return Auth{}, err
	}
	var f configFile
	if err := doc.Decode(&f); err != nil {
		return Auth{}, errNotValid // never err: parsers quote their input
	}
	if f.namesRepeat() {
		return Auth{}, errors.New("kubeconfig has two users or two contexts of one name")
	}
	u, err := f.currentUser()
	if err != nil {
		return Auth{}, err
	}
	return u.auth()
}

// namesRepeat reports whether two contexts or two users have one name.
func (f configFile) namesRepeat() bool {
	contexts, users := map[string]bool{}, map[string]bool{}
	for _, c := range f.Contexts {
		contexts[c.Name] = true
	}
	for _, u := range f.Users {
		users[u.Name] = true
	}
	return len(contexts) < len(f.Contexts) || len(users) < len(f.Users)
}

// currentUser is the user of the current context; the zero user when the file
// has none of that name.
func (f configFile) currentUser() (configUser, error) {
	name := f.CurrentContext
	if name == "" && len(f.Contexts) == 1 {
		name = f.Contexts[0].Name
	}
	for _, c := range f.Contexts {
		if c.Name != name {
			continue
		}
		for _, u := range f.Users {
			if u.Name == c.Context.User {
				return u.User, nil
			}
		}
		return configUser{}, nil
	}
	return configUser{}, errors.New("kubeconfig has no current context")
}

// refused is why u asks for a way to sign in the gateway does not take: it
// would run a program, read a file of the gateway, send a password or act as
// another than the owner of the credential.
func (u configUser) refused() error {
	switch {
	case u.Exec != nil:
		return errors.New("kubeconfig exec plugins are not allowed")
	case u.AuthProvider != nil:
		return errors.New("kubeconfig auth providers are not allowed")
	case u.TokenFile != "" || u.CertFile != "" || u.KeyFile != "":
		return errors.New("kubeconfig must embed credentials")
	case u.Username != "" || u.Password != "":
		return errors.New("kubeconfig basic auth is not supported")
	case u.impersonates():
		return errors.New("kubeconfig impersonation is not supported")
	}
	return nil
}

func (u configUser) impersonates() bool {
	return u.As != nil || u.AsUID != nil || u.AsGroups != nil || u.AsUserExtra != nil
}

// auth is the one embedded token or client certificate of u.
func (u configUser) auth() (Auth, error) {
	if err := u.refused(); err != nil {
		return Auth{}, err
	}
	switch {
	case u.Token != "" && u.hasCert():
		return Auth{}, errors.New("kubeconfig must hold a token or a client certificate, not both")
	case u.Token != "":
		// It goes into an Authorization header.
		if slices.ContainsFunc([]byte(u.Token), func(c byte) bool { return c < 0x21 || c > 0x7E }) {
			return Auth{}, errors.New("kubeconfig token must be printable characters without spaces")
		}
		return Auth{Token: u.Token}, nil
	case u.hasCert():
		return u.pair()
	}
	return Auth{}, errors.New("kubeconfig has no token or client certificate")
}

func (u configUser) hasCert() bool { return u.CertData != "" || u.KeyData != "" }

// pair is the client certificate and key of u, decoded.
func (u configUser) pair() (Auth, error) {
	cert, certErr := base64.StdEncoding.DecodeString(u.CertData)
	key, keyErr := base64.StdEncoding.DecodeString(u.KeyData)
	if certErr != nil || keyErr != nil {
		return Auth{}, errNotValid
	}
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return Auth{}, errors.New("kubeconfig client certificate and key are not a valid pair")
	}
	return Auth{CertPEM: cert, KeyPEM: key}, nil
}
