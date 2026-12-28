-- +goose Up
CREATE TABLE IF NOT EXISTS skill_tags (
    tag_id TEXT CONSTRAINT skill_tags_107_pkey PRIMARY KEY,
    name TEXT NOT NULL UNIQUE
);

CREATE TABLE IF NOT EXISTS skill_tag_assignments (
    skill_id TEXT NOT NULL REFERENCES skills(skill_id) ON DELETE CASCADE,
    tag_id TEXT NOT NULL REFERENCES skill_tags(tag_id),
    CONSTRAINT skill_tag_assignments_107_pkey PRIMARY KEY (skill_id, tag_id)
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM pg_constraint WHERE conrelid='skill_tag_assignments'::regclass AND conname='skill_tag_assignments_107_pkey') THEN
        DROP TABLE skill_tag_assignments;
    END IF;
    IF EXISTS (SELECT FROM pg_constraint WHERE conrelid='skill_tags'::regclass AND conname='skill_tags_107_pkey') THEN
        DROP TABLE skill_tags;
    END IF;
END $$;
-- +goose StatementEnd
