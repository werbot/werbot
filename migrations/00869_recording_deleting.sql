-- +goose Up
-- deleting_at: recording.retention has begun to delete the objects of the recording. From
-- then on it takes no chunk, and a legal hold that is set does not count it. The row goes
-- after the objects. A run that finds it must stay, because of a hold for example, clears
-- the mark. incomplete_at: when a run found that objects of a recording that stays are
-- gone already.
ALTER TABLE recording ADD COLUMN deleting_at timestamptz, ADD COLUMN incomplete_at timestamptz;

-- +goose Down
ALTER TABLE recording DROP COLUMN deleting_at, DROP COLUMN incomplete_at;
