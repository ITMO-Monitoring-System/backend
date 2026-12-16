ALTER TABLE universities_data.lecture_runs ADD COLUMN drain_requested_at TIMESTAMPTZ;

-- The outcome belongs to the run, not to the student's mutable attendance row.
CREATE TABLE visits.observation_outcomes (
    lecture_id BIGINT NOT NULL,
    run_id TEXT NOT NULL,
    request_id TEXT NOT NULL CHECK (request_id <> ''),
    outcome TEXT NOT NULL,
    reason TEXT,
    PRIMARY KEY (lecture_id, run_id, request_id),
    FOREIGN KEY (lecture_id, run_id) REFERENCES universities_data.lecture_runs ON DELETE CASCADE,
    CHECK ((outcome = 'committed' AND reason IS NULL) OR
           (outcome = 'rejected' AND reason IS NOT NULL AND reason IN ('student_missing', 'invalid_result')))
);

-- Existing v1 recognizers can still be waiting for a commit during the upgrade.
INSERT INTO visits.observation_outcomes (lecture_id, run_id, request_id, outcome)
SELECT v.lecture_id, v.run_id::text, o.request_id, 'committed'
FROM visits.lectures_visiting v
JOIN visits.lecture_observations o USING (run_id, user_id)
JOIN universities_data.lecture_runs r ON r.lecture_id = v.lecture_id AND r.run_id = v.run_id::text
WHERE r.drain_version = 1 AND o.request_id <> '';
