// Package usage keeps which people and agents are active in an organization,
// one row per subject and UTC day (usage_daily): plan limits, the usage page
// and the license count read it.
package usage

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/werbot/werbot/internal/usage/dbq"
)

// Kind is the kind of a subject.
type Kind string

// Kinds of subjects.
const (
	KindHuman Kind = "human"
	KindAgent Kind = "agent"
)

// Retention is how long a row is kept (usage.prune).
const Retention = 400 * 24 * time.Hour

// Counts are the active subjects of a period.
type Counts struct{ Humans, Agents int64 }

// Active counts the people and agents of orgID active on the UTC days from
// … to, both included. tx may run in the organization or as werbot_system.
func Active(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, from, to time.Time) (Counts, error) {
	row, err := dbq.New(tx).CountActive(ctx, dbq.CountActiveParams{OrgID: orgID, FromDay: date(from), ToDay: date(to)})
	return Counts(row), err
}

// Subject is a person or an agent with the last UTC day it was active. Name
// is empty for a person who left the organization and for a deleted agent.
type Subject struct {
	Kind    Kind
	ID      uuid.UUID
	Name    string
	LastDay time.Time
}

// Subjects lists the subjects Active counts: people first, then agents, each
// with the last active first.
func Subjects(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, from, to time.Time) ([]Subject, error) {
	rows, err := dbq.New(tx).ListSubjects(ctx, dbq.ListSubjectsParams{OrgID: orgID, FromDay: date(from), ToDay: date(to)})
	out := make([]Subject, len(rows))
	for i, r := range rows {
		out[i] = Subject{Kind: Kind(r.Kind), ID: r.SubjectID, Name: r.Name, LastDay: r.LastDay.Time}
	}
	return out, err
}

// date is the UTC day of t.
func date(t time.Time) pgtype.Date { return pgtype.Date{Time: t.UTC(), Valid: true} }
