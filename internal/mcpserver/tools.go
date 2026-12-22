package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// ResourceCacheTTL is how long list_resources, ssh_exec, db_query and http_request reuse the resource list of a run.
const ResourceCacheTTL = 60 * time.Second

func (s *server) addTools() {
	addTool(s, &mcp.Tool{Name: "list_resources", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		Description: "List the resources this agent may use, with the command classes allowed and those that need an approval."}, s.listResources)
	addTool(s, &mcp.Tool{Name: "ssh_exec", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
		Description: "Run one command on a resource over SSH, without a terminal. Output is capped at 64 KiB. " +
			"A command that needs an approval returns pending_approval: call again with the same resource and command once it is approved. " +
			"The gateway holds such a command for at most 50 seconds, so give it a timeout over 50 seconds: a wait that ends sooner is an error that the command may have run, not pending_approval."}, s.sshExec)
	addTool(s, &mcp.Tool{Name: "db_query", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
		Description: "Run one statement on a database resource and return its rows, each value as text or null. " +
			"A statement that needs an approval returns pending_approval: call again with the same resource and query once it is approved. " +
			"An approval wait ends within 50 seconds; a wait that ends without the gateway's answer is an error that the statement may have run, not pending_approval."}, s.dbQuery)
	addTool(s, &mcp.Tool{Name: "http_request", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
		Description: "Send one HTTP request to a resource that list_resources shows with http_request; the gateway's policy decides each request. " +
			"For cloud types path is an absolute https URL. Redirects are not followed: call again with the path of Location. " +
			"The answer body is capped at 64 KiB; status ok means the resource or the gateway answered, so read http_status and message. " +
			"A request that needs an approval returns pending_approval: call again with the same resource, method, path, query and body once it is approved, " +
			"or submit a plan first."}, s.httpRequest, hideHTTPArgs)
	addTool(s, &mcp.Tool{Name: "request_access", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
		Description: "Ask for access to a resource for a time (Go duration such as 2h; empty: the organization default)."}, s.requestAccess)
	addTool(s, &mcp.Tool{Name: "run_status", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		Description: "Show this run: status, actions used and left, expiry and the approvals it waits for."}, s.runStatus)
}

// resourceCache holds the resource list of each run for ResourceCacheTTL.
type resourceCache struct {
	*runCache[[]*werbotv1.AccessibleResource]
}

func newResourceCache() *resourceCache {
	return &resourceCache{newRunCache[[]*werbotv1.AccessibleResource](ResourceCacheTTL)}
}

// list is the resource list of the run of ctx; fresh skips the cache.
func (c *resourceCache) list(ctx context.Context, api ResourceLister, fresh bool) ([]*werbotv1.AccessibleResource, error) {
	return c.get(ctx, fresh, func(ctx context.Context) ([]*werbotv1.AccessibleResource, error) {
		res, err := api.ListAccessibleResources(ctx, connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetResources(), nil
	})
}

// find looks name up in the cache, asking again on a miss; nil: unknown.
func (c *resourceCache) find(ctx context.Context, api ResourceLister, name string) (*werbotv1.AccessibleResource, error) {
	for _, fresh := range []bool{false, true} {
		rs, err := c.list(ctx, api, fresh)
		if err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(rs, func(r *werbotv1.AccessibleResource) bool { return r.GetName() == name }); i >= 0 {
			return rs[i], nil
		}
	}
	return nil, nil
}

// must is find with an unknown name as an error.
func (c *resourceCache) must(ctx context.Context, api ResourceLister, name string) (*werbotv1.AccessibleResource, error) {
	r, err := c.find(ctx, api, name)
	if err == nil && r == nil {
		err = fmt.Errorf("resource %s not found", name)
	}
	return r, err
}

type noInput struct{}

type resourceInfo struct {
	Name            string            `json:"name"`
	Type            string            `json:"type"`
	Kinds           []string          `json:"kinds,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	AllowedClasses  []string          `json:"allowed_classes,omitempty"`
	ApprovalClasses []string          `json:"approval_classes,omitempty"`
	Requestable     bool              `json:"requestable"`
	HTTPRequest     *HTTPToolOptions  `json:"http_request,omitempty"` // set: the resource accepts http_request
}

type resourcesOutput struct {
	Resources []resourceInfo `json:"resources"`
}

func (s *server) listResources(ctx context.Context, _ noInput) (resourcesOutput, string, error) {
	rs, err := s.cache.list(ctx, s.api.Resources, false)
	if err != nil {
		return resourcesOutput{}, "", err
	}
	out := resourcesOutput{Resources: []resourceInfo{}}
	for _, r := range rs {
		info := resourceInfo{Name: r.GetName(), Type: r.GetType(), Kinds: r.GetKinds(), Labels: r.GetLabels(),
			AllowedClasses: r.GetAllowedClasses(), ApprovalClasses: r.GetApprovalClasses(), Requestable: r.GetRequestable()}
		if opt, ok := httpTypes[r.GetType()]; ok {
			info.HTTPRequest = &opt
		}
		out.Resources = append(out.Resources, info)
	}
	return out, "ok", nil
}

type requestInput struct {
	Resource string `json:"resource" jsonschema:"the resource name"`
	Duration string `json:"duration,omitempty" jsonschema:"how long the access lasts, a Go duration such as 2h; empty: the organization default"`
	Reason   string `json:"reason" jsonschema:"why the access is needed"`
	Ticket   string `json:"ticket,omitempty" jsonschema:"the ITSM ticket key the access is for (a Jira issue key or a ServiceNow number); empty: none"`
}

type requestOutput struct {
	RequestID string `json:"request_id"`
	Status    string `json:"status"`
	URL       string `json:"url"`
}

func (s *server) requestAccess(ctx context.Context, in requestInput) (requestOutput, string, error) {
	req := &werbotv1.CreateRequestRequest{Reason: in.Reason, Ticket: in.Ticket}
	if in.Duration != "" {
		d, err := time.ParseDuration(in.Duration)
		if err != nil {
			return requestOutput{}, "", err
		}
		req.Duration = durationpb.New(d)
	}
	r, err := s.cache.find(ctx, s.api.Resources, in.Resource)
	if err != nil {
		return requestOutput{}, "", err
	}
	if r == nil || !r.GetRequestable() {
		return requestOutput{}, "", errors.New("resource not found or not requestable")
	}
	req.ResourceId = r.GetId()
	res, err := s.api.Requests.CreateRequest(ctx, connect.NewRequest(req))
	if err != nil {
		return requestOutput{}, "", err
	}
	a := res.Msg.GetRequest()
	return requestOutput{RequestID: a.GetId(), Status: a.GetStatus(), URL: a.GetUrl()}, "ok", nil
}

type pendingApproval struct {
	ID       string `json:"id"`
	Resource string `json:"resource"`
	Command  string `json:"command,omitempty"`
	URL      string `json:"url"`
}

type statusOutput struct {
	RunID            string            `json:"run_id"`
	Status           string            `json:"status"`
	Actions          int32             `json:"actions"`
	MaxActions       int32             `json:"max_actions"`
	RemainingActions int32             `json:"remaining_actions"`
	ExpiresAt        string            `json:"expires_at"`
	PendingApprovals []pendingApproval `json:"pending_approvals"`
}

// runStatus reads the run and its pending requests (an agent token lists
// only those of its run).
func (s *server) runStatus(ctx context.Context, _ noInput) (statusOutput, string, error) {
	run, err := mustRun(ctx)
	if err != nil {
		return statusOutput{}, "", err
	}
	res, err := s.api.Agents.GetRun(ctx, connect.NewRequest(&werbotv1.GetRunRequest{Id: run.String()}))
	if err != nil {
		return statusOutput{}, "", err
	}
	pending, err := s.api.Requests.ListRequests(ctx, connect.NewRequest(&werbotv1.ListRequestsRequest{Status: "pending"}))
	if err != nil {
		return statusOutput{}, "", fmt.Errorf("list pending approvals: %w", err)
	}
	r := res.Msg.GetRun()
	out := statusOutput{RunID: r.GetId(), Status: r.GetStatus(), Actions: r.GetActions(), MaxActions: r.GetMaxActions(),
		RemainingActions: max(r.GetMaxActions()-r.GetActions(), 0), ExpiresAt: r.GetExpiresAt().AsTime().UTC().Format(time.RFC3339),
		PendingApprovals: []pendingApproval{}}
	for _, a := range pending.Msg.GetRequests() {
		out.PendingApprovals = append(out.PendingApprovals, pendingApproval{ID: a.GetId(), Resource: a.GetResourceName(), Command: a.GetCommand(), URL: a.GetUrl()})
	}
	return out, "ok", nil
}
