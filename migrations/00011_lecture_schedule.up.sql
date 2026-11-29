ALTER TABLE universities_data.lectures
    ADD COLUMN duration_minutes integer NOT NULL DEFAULT 90 CHECK (duration_minutes BETWEEN 1 AND 1440),
    ADD COLUMN room varchar(120) NOT NULL DEFAULT '',
    ADD COLUMN camera varchar(120) NOT NULL DEFAULT '';

CREATE INDEX lectures_room_date_idx
    ON universities_data.lectures (lower(room), date) WHERE room <> '';
