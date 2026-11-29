// Package elasticsearch registers the "elasticsearch" resource type.
package elasticsearch

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"google.golang.org/protobuf/proto"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// TypeName is the registry name of the type.
const TypeName = "elasticsearch"

// DefaultPort is the port of a url without one.
const DefaultPort = 9200

// MarkHeader marks the gateway's own answers; the gateway removes it from
// the database's (Ruling G9).
const MarkHeader = "X-Werbot-Response"

const (
	maxURL  = 2048
	maxName = 256
)

func init() {
	connector.Register(connector.Type{
		Name:         TypeName,
		Category:     connector.CategoryDatabases,
		NewConfig:    func() proto.Message { return &elasticsearchv1.Config{} },
		Validate:     Validate,
		Credentials:  []connector.CredentialKind{connector.CredentialPassword, connector.CredentialAPIKey},
		Actions:      []string{"elasticsearch.connect", "elasticsearch.query"},
		Level:        "L3",
		Kinds:        []connector.Kind{connector.KindStream},
		Recorded:     []connector.Kind{connector.KindStream},
		RecordFormat: connector.RecordQuerylog,
		Endpoint:     Endpoint,
	})
}

// ParseURL parses the url of a *elasticsearchv1.Config: http or https, a
// host, an optional port, no userinfo, query or fragment, a path empty or "/".
func ParseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxURL || !validAuthority(u) || !validRest(u) {
		return nil, errors.New("elasticsearch: invalid url")
	}
	return u, nil
}

func validAuthority(u *url.URL) bool {
	if (u.Scheme != "http" && u.Scheme != "https") || !connector.ValidHost(u.Hostname()) || u.User != nil {
		return false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		return err == nil && n > 0
	}
	return true
}

func validRest(u *url.URL) bool {
	return u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Opaque == "" && u.RawPath == "" &&
		(u.Path == "" || u.Path == "/")
}

// Endpoint is the database host and port of a *elasticsearchv1.Config; the
// port is the one of the url, else 9200.
func Endpoint(m proto.Message) connector.Endpoint {
	u, err := ParseURL(m.(*elasticsearchv1.Config).GetUrl())
	if err != nil {
		return connector.Endpoint{}
	}
	port := uint64(DefaultPort)
	if p := u.Port(); p != "" {
		port, _ = strconv.ParseUint(p, 10, 16)
	}
	return connector.Endpoint{Host: u.Hostname(), Ports: []connector.PortRange{{Port: uint16(port)}}}
}

// Validate checks a *elasticsearchv1.Config. The error names the invalid field.
func Validate(m proto.Message) error {
	c, ok := m.(*elasticsearchv1.Config)
	if !ok {
		return fmt.Errorf("elasticsearch: unexpected config type %T", m)
	}
	if _, err := ParseURL(c.GetUrl()); err != nil {
		return err
	}
	if !connector.ValidCAPEM(c.GetCaPem(), false) {
		return errors.New("elasticsearch: invalid ca_pem")
	}
	if sqlclass.ValidGlobs(c.GetSecretTables()) != nil {
		return errors.New("elasticsearch: invalid secret_tables")
	}
	if !connector.ValidLogin(c.GetUsername(), maxName) {
		return errors.New("elasticsearch: invalid username")
	}
	if !connector.ValidLogin(c.GetAgentUsername(), maxName) {
		return errors.New("elasticsearch: invalid agent_username")
	}
	return nil
}
