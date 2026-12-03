ALTER TABLE universities_data.lecture_runs ADD COLUMN interrupted_at timestamptz;

-- The start is the only historical timestamp available for old interruptions.
UPDATE universities_data.lecture_runs SET interrupted_at = started_at WHERE interrupted;

CREATE INDEX lecture_runs_started_at_idx ON universities_data.lecture_runs (lecture_id, started_at);
