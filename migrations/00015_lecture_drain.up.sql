ALTER TABLE universities_data.lecture_runs
    ADD COLUMN drain_version SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN drain_queue TEXT,
    ADD COLUMN drain_cleanup_done BOOLEAN NOT NULL DEFAULT false,
    ADD CONSTRAINT lecture_runs_drain_cleanup_check CHECK (
        NOT drain_cleanup_done OR (drain_version = 1 AND finished AND NOT interrupted)
    ),
    ADD CONSTRAINT lecture_runs_drain_version_check CHECK (
        (drain_version = 0 AND drain_queue IS NULL)
        OR (drain_version = 1 AND run_id <> '' AND (
            (drain_queue IS NOT NULL AND drain_queue <> '')
            OR (finished AND interrupted AND drain_queue IS NULL)
        ))
    );
