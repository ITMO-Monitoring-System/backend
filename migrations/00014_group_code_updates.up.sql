BEGIN;

ALTER TABLE universities_data.groups
    ADD COLUMN revision bigint GENERATED ALWAYS AS IDENTITY;

ALTER TABLE universities_data.students_groups
    DROP CONSTRAINT students_groups_group_code_fkey,
    ADD CONSTRAINT students_groups_group_code_fkey
        FOREIGN KEY (group_code) REFERENCES universities_data.groups (code) ON UPDATE CASCADE;

ALTER TABLE universities_data.lectures_groups
    DROP CONSTRAINT lectures_groups_group_id_fkey,
    ADD CONSTRAINT lectures_groups_group_id_fkey
        FOREIGN KEY (group_id) REFERENCES universities_data.groups (code) ON UPDATE CASCADE;

ALTER TABLE universities_data.practices_groups
    DROP CONSTRAINT practices_groups_group_id_fkey,
    ADD CONSTRAINT practices_groups_group_id_fkey
        FOREIGN KEY (group_id) REFERENCES universities_data.groups (code) ON UPDATE CASCADE;

COMMIT;
