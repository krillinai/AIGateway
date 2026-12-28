-- +goose Up
-- 旧版 Clawee 的 91 号迁移也创建过这些字段。只标记本次实际新增的对象。
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='skill_spaces'::regclass AND attname='space_type' AND NOT attisdropped) THEN
        ALTER TABLE skill_spaces ADD COLUMN space_type TEXT NOT NULL DEFAULT 'normal'
            CHECK (space_type IN ('normal','department','company'));
        COMMENT ON COLUMN skill_spaces.space_type IS '技能空间类型（00106）';
    END IF;
    IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='skill_spaces'::regclass AND attname='hrbp_user_id' AND NOT attisdropped) THEN
        ALTER TABLE skill_spaces ADD COLUMN hrbp_user_id TEXT REFERENCES accounts(user_id) ON DELETE SET NULL;
        COMMENT ON COLUMN skill_spaces.hrbp_user_id IS '部门审核 HRBP 账户（00106）';
    END IF;
    IF NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid='skill_spaces'::regclass AND conname='skill_space_hrbp_department') THEN
        ALTER TABLE skill_spaces ADD CONSTRAINT skill_space_hrbp_department CHECK (space_type='department' OR hrbp_user_id IS NULL);
        COMMENT ON CONSTRAINT skill_space_hrbp_department ON skill_spaces IS '仅部门空间允许配置 HRBP（00106）';
    END IF;
    IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='approval_requests'::regclass AND attname='review_departments' AND NOT attisdropped) THEN
        ALTER TABLE approval_requests ADD COLUMN review_departments JSONB NOT NULL DEFAULT '[]';
        COMMENT ON COLUMN approval_requests.review_departments IS '审核部门快照（00106）';
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM pg_constraint WHERE conrelid='skill_spaces'::regclass AND conname='skill_space_hrbp_department' AND obj_description(oid,'pg_constraint') LIKE '%（00106）') THEN
        ALTER TABLE skill_spaces DROP CONSTRAINT skill_space_hrbp_department;
    END IF;
    IF EXISTS (SELECT FROM pg_attribute WHERE attrelid='approval_requests'::regclass AND attname='review_departments' AND col_description(attrelid, attnum) LIKE '%（00106）') THEN
        ALTER TABLE approval_requests DROP COLUMN review_departments;
    END IF;
    IF EXISTS (SELECT FROM pg_attribute WHERE attrelid='skill_spaces'::regclass AND attname='hrbp_user_id' AND col_description(attrelid, attnum) LIKE '%（00106）') THEN
        ALTER TABLE skill_spaces DROP COLUMN hrbp_user_id;
    END IF;
    IF EXISTS (SELECT FROM pg_attribute WHERE attrelid='skill_spaces'::regclass AND attname='space_type' AND col_description(attrelid, attnum) LIKE '%（00106）') THEN
        ALTER TABLE skill_spaces DROP COLUMN space_type;
    END IF;
END $$;
-- +goose StatementEnd
