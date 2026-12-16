package ocsf

import "github.com/werbot/werbot/internal/audit/export"

// Classify is the class name, class_uid and activity_id Map gives n; it is
// the export.Classifier of the LEEF format and never fails.
func Classify(n export.Native) (name string, classUID, activityID int, err error) {
	m := classify(&n)
	return m.name, m.uid, m.activity, nil
}
