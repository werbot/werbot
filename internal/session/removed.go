package session

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/session/dbq"
)

// reasonGatewayRemoved is why the sessions of an instance end that somebody removes: the
// reason of the request to end them, and of the end that the gateway did not confirm.
const reasonGatewayRemoved = "gateway_removed"

// EndOnInstances asks, in tx, to end the sessions of the instances of orgID, and returns
// those that are not finished: sessions that an instance may still run, or whose recording
// has not arrived. known is what the last call returned, nil at the first one, which also
// looks at the sessions that ended in the last day. wait: one of them is on a connected
// instance, or there are more to ask, so another call can find fewer.
func (s *Service) EndOnInstances(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, instances, known []uuid.UUID) (left []uuid.UUID, wait bool, err error) {
	st := newStore(tx)
	rows, err := st.TerminateInstanceSessions(ctx, dbq.TerminateInstanceSessionsParams{OrgID: orgID, InstanceIds: instances,
		Reason: reasonGatewayRemoved, Portion: askPortion})
	if err != nil {
		return nil, false, err
	}
	asked := make([]dbq.TerminateUserSessionsRow, len(rows))
	for i, r := range rows {
		asked[i] = dbq.TerminateUserSessionsRow{ID: r.ID, GatewayInstanceID: r.GatewayInstanceID}
	}
	if err := askedToEnd(ctx, tx, orgID, asked, reasonGatewayRemoved); err != nil {
		return nil, false, err
	}
	open, err := st.UnfinishedSessions(ctx, dbq.UnfinishedSessionsParams{OrgID: orgID, InstanceIds: instances, Known: known, First: known == nil, Recorded: recordedKinds()})
	if err != nil {
		return nil, false, err
	}
	left, wait = make([]uuid.UUID, len(open)), len(rows) == askPortion
	for i, r := range open {
		left[i] = r.ID
		wait = wait || r.Connected
	}
	return left, wait, nil
}

// recordedKinds are the "<type>/<kind>" of the sessions that are recorded.
func recordedKinds() (out []string) {
	for _, t := range connector.Types() {
		for _, k := range t.Recorded {
			out = append(out, t.Name+"/"+string(k))
		}
	}
	return out
}

// neverSilent keeps endLostOf from the sessions of an instance that is only silent.
const neverSilent = 10 * 365 * 24 * time.Hour

// EndRemoved is EndLost for the sessions of orgID whose instance is deleted.
func (s *Service) EndRemoved(ctx context.Context, orgID uuid.UUID) error {
	_, err := s.endLostOf(ctx, orgID, neverSilent)
	return err
}
