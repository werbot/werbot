package esconnector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/gateway"
)

// maxSecurityReply bounds a _security reply the check reads.
const maxSecurityReply = 4 << 20

// The privileges an agent_readonly account may hold (R5); applications are
// not checked.
var (
	readIndexPrivs   = []string{"read", "view_index_metadata", "monitor", "read_cross_cluster"}
	readClusterPrivs = []string{"monitor"}
)

var (
	errKeyNotFound = errors.New("elasticsearch: api key not found")
	errConnect     = errors.New("elasticsearch: connection failed")
)

// privileges are the parts of a role descriptor or a _privileges reply the
// check reads. global is an object in a descriptor and an array in
// _privileges: either is a finding unless empty.
type privileges struct {
	Cluster       []string          `json:"cluster"`
	Indices       []indexPrivileges `json:"indices"`
	RemoteIndices []indexPrivileges `json:"remote_indices"`
	RunAs         []string          `json:"run_as"`
	Global        json.RawMessage   `json:"global"`
	RemoteCluster json.RawMessage   `json:"remote_cluster"`
}

type indexPrivileges struct {
	Names      []string `json:"names"`
	Privileges []string `json:"privileges"`
}

// CheckReadonly verifies that the agent_readonly credential of r can write
// nothing (Ruling C14): GET /_security/_authenticate as the agent; an API
// key reads itself (api_key?id=<id>&owner=true) and its role descriptors
// are checked, or, without any, the owner's _privileges; a user's
// _privileges are checked. Index privileges beyond readIndexPrivs, cluster
// privileges beyond monitor, run_as, global and remote_cluster are
// findings, has_write with the first five; any failure is error. primary is
// not used.
func (Connector) CheckReadonly(ctx context.Context, r gateway.Resource, _, agent gateway.Secret,
	dial func(ctx context.Context, network, address string) (net.Conn, error),
) (status, detail string) {
	findings, err := checkReadonly(ctx, r, agent, dial)
	return gateway.ReadonlyResult(findings, err, agent)
}

func checkReadonly(ctx context.Context, r gateway.Resource, agent gateway.Secret,
	dial func(ctx context.Context, network, address string) (net.Conn, error),
) ([]string, error) {
	// the agent's session: its transport through dial and its Authorization
	c, err := newSession(&gateway.Session{Resource: r, Secret: agent, Dial: dial}, gateway.SessionHooks{Limits: &gateway.AgentLimits{}})
	if err != nil {
		return nil, err
	}
	defer c.tr.CloseIdleConnections()
	var who struct {
		APIKey struct {
			ID string `json:"id"`
		} `json:"api_key"`
	}
	if err := c.security(ctx, "/_security/_authenticate", &who); err != nil {
		return nil, err
	}
	if who.APIKey.ID == "" {
		return c.ownPrivileges(ctx)
	}
	descriptors, err := c.keyDescriptors(ctx, who.APIKey.ID)
	if err != nil {
		return nil, err
	}
	if len(descriptors) == 0 { // the key has its owner's privileges
		return c.ownPrivileges(ctx)
	}
	var findings []string
	for _, name := range slices.Sorted(maps.Keys(descriptors)) {
		findings = append(findings, descriptors[name].findings()...)
	}
	return findings, nil
}

// keyDescriptors are the role descriptors of the caller's API key id.
func (c *session) keyDescriptors(ctx context.Context, id string) (map[string]privileges, error) {
	var keys struct {
		APIKeys []struct {
			ID              string                `json:"id"`
			RoleDescriptors map[string]privileges `json:"role_descriptors"`
		} `json:"api_keys"`
	}
	if err := c.security(ctx, "/_security/api_key?"+url.Values{"id": {id}, "owner": {"true"}}.Encode(), &keys); err != nil {
		return nil, err
	}
	for _, k := range keys.APIKeys {
		if k.ID == id {
			return k.RoleDescriptors, nil
		}
	}
	return nil, errKeyNotFound
}

// ownPrivileges are the findings of the caller's _privileges.
func (c *session) ownPrivileges(ctx context.Context) ([]string, error) {
	var p privileges
	if err := c.security(ctx, "/_security/user/_privileges", &p); err != nil {
		return nil, err
	}
	return p.findings(), nil
}

// security GETs path from the database with the session's Authorization and
// decodes the 200 JSON reply into v; any other status is "http <code>".
func (c *session) security(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.target.String()+path, nil)
	if err != nil {
		return err
	}
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	hc := &http.Client{Transport: c.tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := hc.Do(req)
	if err != nil { // its text names the address and the TLS or dial detail
		return errConnect
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxSecurityReply)).Decode(v); err != nil {
		name, _, _ := strings.Cut(path, "?")
		return errors.New("elasticsearch: unrecognized " + name + " reply")
	}
	return nil
}

// findings of p, in order: cluster, indices, remote_indices, run_as,
// global, remote_cluster.
func (p privileges) findings() []string {
	var out []string
	for _, priv := range p.Cluster {
		if !slices.Contains(readClusterPrivs, priv) {
			out = append(out, "cluster privilege "+priv)
		}
	}
	for _, ip := range slices.Concat(p.Indices, p.RemoteIndices) {
		for _, priv := range ip.Privileges {
			if !slices.Contains(readIndexPrivs, priv) {
				out = append(out, "index privilege "+priv+" on "+strings.Join(ip.Names, ","))
			}
		}
	}
	if len(p.RunAs) > 0 {
		out = append(out, "run_as is not empty")
	}
	if !emptyJSON(p.Global) {
		out = append(out, "global privileges are not empty")
	}
	if !emptyJSON(p.RemoteCluster) {
		out = append(out, "remote_cluster is not empty")
	}
	return out
}

// emptyJSON reports an absent, null, [] or {} value.
func emptyJSON(raw json.RawMessage) bool {
	s := string(bytes.Join(bytes.Fields(raw), nil))
	return s == "" || s == "null" || s == "[]" || s == "{}"
}
