package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/krillinai/Clawee/server/db/migrations"
	"github.com/krillinai/Clawee/server/internal/skillhub"
)

func TestLegacyDSHAndSkillMigrationsOnPostgres(t *testing.T) {
	ctx := context.Background()
	pool := openMCPGatewayPostgresTestPool(t)
	db := stdlib.OpenDB(*pool.Config().ConnConfig)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 105); err != nil {
		t.Fatal(err)
	}
	// 旧库已占用 105 号，但只有技能治理结构，缺少 Desktop 登录对象。
	if _, err := pool.Exec(ctx, `
DROP TRIGGER revoke_dsh_on_account_disable ON accounts;
DROP FUNCTION revoke_dsh_on_account_disable();
DROP TABLE dsh_model_credentials, dsh_authorization_codes, dsh_browser_authorizations;
ALTER TABLE skill_spaces ADD COLUMN space_type TEXT NOT NULL DEFAULT 'normal', ADD COLUMN hrbp_user_id TEXT;
ALTER TABLE approval_requests ADD COLUMN review_departments JSONB NOT NULL DEFAULT '[]';
CREATE TABLE skill_tags (tag_id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE);
CREATE TABLE skill_tag_assignments (skill_id TEXT, tag_id TEXT REFERENCES skill_tags(tag_id), PRIMARY KEY(skill_id, tag_id));
INSERT INTO skill_tags VALUES ('legacy', '保留标签');
INSERT INTO skill_tag_assignments VALUES ('old-skill', 'legacy');
`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 108); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO dsh_browser_authorizations VALUES (repeat('a',64), 'query', now());
SELECT * FROM dsh_authorization_codes, dsh_model_credentials LIMIT 0;
ALTER TABLE accounts ENABLE TRIGGER revoke_dsh_on_account_disable;`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 105); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `SELECT space_type,hrbp_user_id,review_departments FROM skill_spaces,approval_requests LIMIT 0`); err != nil {
		t.Fatal(err)
	}
	var count int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM skill_tag_assignments JOIN skill_tags USING(tag_id)
CROSS JOIN dsh_browser_authorizations WHERE name='保留标签' AND skill_id='old-skill' AND authorize_query='query'`).Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("回退后旧标签和登录授权应保留，实际 %d，错误 %v", count, err)
	}
}

func TestSkillTagsMigrationOnPostgres(t *testing.T) {
	ctx := context.Background()
	pool := openMCPGatewayPostgresTestPool(t)
	db := stdlib.OpenDB(*pool.Config().ConnConfig)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO skills (skill_id, name, created_by, created_at, updated_at) VALUES ('legacy','legacy','system',now(),now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 107); err != nil {
		t.Fatal(err)
	}
	store := skillhub.NewPostgresStore(pool)
	service := skillhub.NewService(skillhub.Config{Store: store})
	const editor = "tag-editor"
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (user_id,email,name,password_hash,status,created_at,updated_at) VALUES ($1,'editor@example.test','编辑者','unused','active',now(),now())`, editor); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetSpaceMember(ctx, skillhub.DefaultSpaceID, editor, []string{skillhub.SpaceActionRead}, editor, false); err != nil {
		t.Fatal(err)
	}
	if tags, err := service.SkillTags(ctx, "legacy"); err != nil || len(tags) != 0 {
		t.Fatalf("legacy tags = %#v, %v", tags, err)
	}
	finance, err := service.SaveTag(ctx, "", "财务 Finance")
	if err != nil {
		t.Fatal(err)
	}
	ops, err := service.SaveTag(ctx, "", "运营 Operations")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	proposed := skillhub.Skill{SkillID: "tagged", Name: "tagged", SpaceID: skillhub.DefaultSpaceID, CreatedBy: "system", CreatedAt: now, UpdatedAt: now}
	version := skillhub.Version{VersionID: "tagged-v1", Version: "1.0", Description: "测试技能", PackagePath: "tagged.zip", PackageSHA256: "digest", CreatedAt: now, UploadedByUserID: editor}
	options := skillhub.CreateVersionOptions{TagIDs: []string{finance.TagID, "missing"}, Origin: "admin_upload", Resolution: skillhub.VersionResolutionByName}
	if _, _, err := store.CreateVersion(ctx, proposed, version, options); !errors.Is(err, skillhub.ErrTagNotFound) {
		t.Fatalf("invalid tagged upload = %v", err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM skills WHERE skill_id='tagged')`).Scan(&exists); err != nil || exists {
		t.Fatalf("invalid upload left a skill = %v, %v", exists, err)
	}
	options.TagIDs = []string{finance.TagID, ops.TagID}
	if _, _, err := store.CreateVersion(ctx, proposed, version, options); err != nil {
		t.Fatal(err)
	}
	before, err := service.SkillTags(ctx, proposed.SkillID)
	if err != nil || len(before) != 2 {
		t.Fatalf("upload tags = %#v, %v", before, err)
	}
	if err := service.SetSkillTags(ctx, editor, proposed.SkillID, []string{finance.TagID, "missing"}); !errors.Is(err, skillhub.ErrTagNotFound) {
		t.Fatalf("invalid edit = %v", err)
	}
	if after, err := service.SkillTags(ctx, proposed.SkillID); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("invalid edit lost tags = %#v, %v", after, err)
	}
	if err := service.SetSkillTags(ctx, editor, proposed.SkillID, []string{ops.TagID, ops.TagID}); err != nil {
		t.Fatal(err)
	}
	renamed, err := service.SaveTag(ctx, ops.TagID, "运营管理")
	if err != nil {
		t.Fatal(err)
	}
	if tags, err := service.SkillTags(ctx, proposed.SkillID); err != nil || !reflect.DeepEqual(tags, []skillhub.Tag{renamed}) {
		t.Fatalf("renamed tags = %#v, %v", tags, err)
	}
	if _, err := service.SetSpaceMember(ctx, skillhub.DefaultSpaceID, editor, []string{skillhub.SpaceActionRead, skillhub.SpaceActionWrite}, editor, true); err != nil {
		t.Fatal(err)
	}
	lookup := skillhub.CreateVersionOptions{Origin: "app_upload", Resolution: skillhub.VersionResolutionByName, ConfirmExisting: true, TagIDs: []string{finance.TagID}}
	var matched *skillhub.ExistingSkillUploadError
	if _, _, err := store.CreateVersion(ctx, proposed, version, lookup); !errors.As(err, &matched) || matched.SkillID != proposed.SkillID || !reflect.DeepEqual(matched.Tags, []skillhub.Tag{renamed}) {
		t.Fatalf("lookup = %#v, %v", matched, err)
	}
	replacement := skillhub.CreateVersionOptions{Origin: "app_upload", Resolution: skillhub.VersionResolutionReplace, TargetSkillID: proposed.SkillID, ReplaceTags: true, TagIDs: []string{finance.TagID}}
	version.VersionID, version.Version = "tagged-v2", "1.1"
	replacement.ReviewDepartmentIDs = []string{"invalid-for-normal-space"}
	if _, _, err := store.CreateVersion(ctx, proposed, version, replacement); !errors.Is(err, skillhub.ErrInvalidRequest) {
		t.Fatalf("invalid replacement = %v", err)
	}
	if tags, err := service.SkillTags(ctx, proposed.SkillID); err != nil || !reflect.DeepEqual(tags, []skillhub.Tag{renamed}) {
		t.Fatalf("failed upload changed tags = %#v, %v", tags, err)
	}
	replacement.ReviewDepartmentIDs = nil
	if _, _, err := store.CreateVersion(ctx, proposed, version, replacement); err != nil {
		t.Fatal(err)
	}
	if tags, err := service.SkillTags(ctx, proposed.SkillID); err != nil || !reflect.DeepEqual(tags, []skillhub.Tag{finance}) {
		t.Fatalf("replaced tags = %#v, %v", tags, err)
	}
	version.VersionID, version.Version = "tagged-v3", "1.2"
	replacement.TagIDs = nil
	if _, _, err := store.CreateVersion(ctx, proposed, version, replacement); err != nil {
		t.Fatal(err)
	}
	if tags, err := service.SkillTags(ctx, proposed.SkillID); err != nil || len(tags) != 0 {
		t.Fatalf("cleared tags = %#v, %v", tags, err)
	}
	if err := service.SetSkillTags(ctx, editor, proposed.SkillID, []string{renamed.TagID}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO skill_spaces (space_id,name,created_by,updated_by,created_at,updated_at) VALUES ('private','不可访问','system','system',now(),now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := service.MoveSkillsToSpace(ctx, []string{proposed.SkillID}, "private"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateVersion(ctx, proposed, version, lookup); !errors.Is(err, skillhub.ErrConflict) {
		t.Fatalf("cross-space lookup = %v", err)
	}
	if err := service.SetSkillTags(ctx, editor, proposed.SkillID, nil); !errors.Is(err, skillhub.ErrNotFound) {
		t.Fatalf("edit after move = %v", err)
	}
	if tags, err := service.SkillTags(ctx, proposed.SkillID); err != nil || !reflect.DeepEqual(tags, []skillhub.Tag{renamed}) {
		t.Fatalf("moved tags = %#v, %v", tags, err)
	}
	if _, err := provider.DownTo(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM skills WHERE skill_id='tagged')`).Scan(&exists); err != nil || !exists {
		t.Fatalf("down migration removed a skill = %v, %v", !exists, err)
	}
}
