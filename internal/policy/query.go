package policy

import (
	"context"
	"slices"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// agentReadonly is the Cedar condition of a resource with a verified
// agent_readonly credential; has makes a missing attribute false, not an
// evaluation error.
const agentReadonly = "resource has agent_readonly && resource.agent_readonly"

// queryActions are the references of the query actions of types, by type name.
func queryActions(types []connector.Type) []string {
	var out []string
	for _, t := range types {
		if a, ok := t.QueryAction(); ok {
			out = append(out, actionRef(a))
		}
	}
	return out
}

// callActions are the references of the call actions of types, by type name.
func callActions(types []connector.Type) []string {
	var out []string
	for _, t := range types {
		if a, ok := t.CallAction(); ok {
			out = append(out, actionRef(a))
		}
	}
	return out
}

// sftpActions are the references of the sftp actions of types, by type name.
func sftpActions(types []connector.Type) []string {
	var out []string
	for _, t := range types {
		if a, ok := t.SFTPAction(); ok {
			out = append(out, actionRef(a))
		}
	}
	return out
}

// operationActions are the actions that run one operation, which command
// rules cover: the exec actions, then the query, the call and the sftp
// actions of the registered types.
func operationActions() []string { return operationsOf(connector.Types()) }

// agentOperationActions are the operationActions a rule can open to agents: they
// run no commands of a ChildExec type.
func agentOperationActions() []string {
	return operationsOf(slices.DeleteFunc(connector.Types(), connector.Type.ChildExec))
}

func operationsOf(types []connector.Type) []string {
	return slices.Concat(execActions(types), queryActions(types), callActions(types), sftpActions(types))
}

// operationAction is the action of t that runs one operation and the kind of
// its session: exec, else query on a stream.
func operationAction(t connector.Type) (string, connector.Kind, bool) {
	if a, ok := t.ExecAction(); ok {
		return a, connector.KindExec, true
	}
	a, ok := t.QueryAction()
	return a, connector.KindStream, ok
}

// sqlOptions are those of a text checked for the caller of ctx: its costly
// texts wait for each other, whomever they are checked for.
func (c check) sqlOptions(ctx context.Context) sqlclass.Options {
	return sqlclass.Options{SecretTables: c.res.SecretTables, Preset: c.res.Preset, Person: actor(ctx).String(), Context: ctx}
}

// testQuery classifies the query text command with the dialect of the type and
// the secret tables and the preset of the resource, and decides it in the resource database:
// connect first, then action. A query has no paths and no cwd.
func (c check) testQuery(ctx context.Context, action, command string) (CommandResult, error) {
	r := sqlclass.Classify(sqlclass.Dialect(c.typ.Name), command, c.sqlOptions(ctx))
	out := CommandResult{Classes: make([]string, len(r.Classes)), Transient: r.Transient}
	for i, cl := range r.Classes {
		out.Classes[i] = string(cl)
	}
	c.req.Kind = string(connector.KindStream)
	query := c.req
	query.Action, query.Command, query.Classes = action, command, out.Classes
	query.DBName, query.Tables, query.WriteTables = c.res.Database, r.Tables, r.WriteTables
	var err error
	out.Decision, err = c.decide(ctx, query)
	return out, err
}
