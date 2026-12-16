ALTER TABLE universities_data.lecture_runs
    DROP CONSTRAINT lecture_runs_drain_version_check,
    DROP CONSTRAINT lecture_runs_drain_cleanup_check,
    DROP COLUMN drain_queue,
    DROP COLUMN drain_cleanup_done,
    DROP COLUMN drain_version;
