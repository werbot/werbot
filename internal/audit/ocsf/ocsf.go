// Package ocsf maps export events to OCSF 1.9.0 with the security_control
// and record_integrity profiles.
package ocsf

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/hashchain"
)

// SchemaVersion is the OCSF version of every event.
const SchemaVersion = "1.9.0"

// event is one OCSF event; class objects are set by the class's fill.
type event struct {
	Metadata    metadata  `json:"metadata"`
	ClassUID    int       `json:"class_uid"`
	CategoryUID int       `json:"category_uid"`
	ActivityID  int       `json:"activity_id"`
	TypeUID     int       `json:"type_uid"`
	SeverityID  int       `json:"severity_id"`
	StatusID    int       `json:"status_id"`
	Time        int64     `json:"time"`
	Actor       *actor    `json:"actor,omitempty"`
	SrcEndpoint *endpoint `json:"src_endpoint,omitempty"`

	User        *user        `json:"user,omitempty"`
	Service     *ref         `json:"service,omitempty"`
	Privileges  []string     `json:"privileges,omitempty"`
	Group       *ref         `json:"group,omitempty"`
	IAMRole     *ref         `json:"iam_role,omitempty"`
	Entity      *entity      `json:"entity,omitempty"`
	DstEndpoint *endpoint    `json:"dst_endpoint,omitempty"`
	Session     *ref         `json:"session,omitempty"`
	ConnInfo    *connInfo    `json:"connection_info,omitempty"`
	Database    *database    `json:"database,omitempty"`
	QueryInfo   *queryInfo   `json:"query_info,omitempty"`
	File        *file        `json:"file,omitempty"`
	API         *api         `json:"api,omitempty"`
	FindingInfo *findingInfo `json:"finding_info,omitempty"`
	Evidences   []evidence   `json:"evidences,omitempty"`
	IsAlert     bool         `json:"is_alert,omitempty"`

	ActionID       int             `json:"action_id,omitempty"`      // security_control
	DispositionID  int             `json:"disposition_id,omitempty"` // security_control
	Authorizations []authorization `json:"authorizations,omitempty"` // security_control

	Unmapped struct {
		Werbot werbot `json:"werbot"`
	} `json:"unmapped"`
}

// Map maps e to OCSF; version is the Werbot version. A non-nil chain adds
// the record_integrity attestation and moves to e.
func Map(e export.Event, chain *export.Chain, version string) (export.Record, error) {
	n, err := export.ParseNative(e)
	if err != nil {
		return export.Record{}, err
	}
	m := classify(&n)
	ev := newEvent(&n, m, version)
	m.fill(&ev, &n)
	securityControl(&ev, &n)
	if chain != nil {
		ev.Metadata.Profiles = append(ev.Metadata.Profiles, "record_integrity")
	}
	body, err := json.Marshal(&ev)
	if err != nil {
		return export.Record{}, fmt.Errorf("ocsf: encode event %s: %w", e.ID, err)
	}
	if chain != nil {
		if body, err = attest(body, e, chain); err != nil {
			return export.Record{}, err
		}
	}
	return export.Record{ID: e.ID, Time: e.Time, Name: m.name, Severity: ev.SeverityID, Body: body}, nil
}

// attestation is one record_integrity attestation of the sink's hash chain.
type attestation struct {
	ChainUID    string      `json:"chain_uid"`
	Fingerprint fingerprint `json:"fingerprint"`
	PrevEvent   *prevEvent  `json:"prev_event,omitempty"`
}

type fingerprint struct {
	AlgorithmID int    `json:"algorithm_id"` // 3 SHA-256
	EncodingID  int    `json:"encoding_id"`  // 1 Hex
	Value       string `json:"value"`
}

type prevEvent struct {
	UID         string      `json:"uid"`
	Fingerprint fingerprint `json:"fingerprint"`
}

// attestationKey starts the last member of an attested event; the hash
// covers the event without it: body[:i] + "}".
const attestationKey = `,"attestation_list":`

// attest appends attestation_list to body, the hash of body chained to the
// previous event (genesis before the first), and moves chain to e.
func attest(body []byte, e export.Event, chain *export.Chain) ([]byte, error) {
	prev := chain.Prev
	if len(prev) == 0 {
		prev = hashchain.Genesis()
	}
	h := hashchain.Next(prev, body)
	a := attestation{ChainUID: chain.UID, Fingerprint: fingerprintOf(h)}
	if len(chain.Prev) > 0 {
		a.PrevEvent = &prevEvent{UID: chain.PrevID.String(), Fingerprint: fingerprintOf(chain.Prev)}
	}
	list, err := json.Marshal([]attestation{a})
	if err != nil {
		return nil, fmt.Errorf("ocsf: encode attestation of %s: %w", e.ID, err)
	}
	out := bytes.NewBuffer(make([]byte, 0, len(body)+len(attestationKey)+len(list)))
	out.Write(body[:len(body)-1])
	out.WriteString(attestationKey)
	out.Write(list)
	out.WriteByte('}')
	chain.Prev, chain.PrevID = h, e.ID
	return out.Bytes(), nil
}

// fingerprintOf is the hex SHA-256 fingerprint of hash h.
func fingerprintOf(h []byte) fingerprint {
	return fingerprint{AlgorithmID: 3, EncodingID: 1, Value: hex.EncodeToString(h)}
}
