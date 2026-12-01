DROP INDEX universities_data.lectures_room_date_idx;

ALTER TABLE universities_data.lectures
    DROP COLUMN revision,
    DROP COLUMN camera,
    DROP COLUMN room,
    DROP COLUMN duration_minutes;
