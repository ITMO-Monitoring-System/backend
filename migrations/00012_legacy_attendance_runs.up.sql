-- A producer without a run_id reuses its callback key across lecture launches.
ALTER TABLE universities_data.lecture_runs ADD COLUMN legacy_attendance_run_id uuid;
UPDATE universities_data.lecture_runs SET legacy_attendance_run_id = gen_random_uuid() WHERE run_id = '';
