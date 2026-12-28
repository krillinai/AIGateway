package store

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/krillinai/Clawee/server/internal/skillhub"
)

func TestSkillDepartmentReviewOnPostgres(t *testing.T) {
	ctx := context.Background()
	pool, _ := skillRoleTestDatabase(t, 107)
	seedSkillRoleAccounts(t, pool)
	store := skillhub.NewPostgresStore(pool)
	service := skillhub.NewService(skillhub.Config{Store: store, PackageRoot: t.TempDir()})
	department, err := service.CreateSpace(ctx, "市场部", "", "writer", skillhub.SpaceSettings{Type: skillhub.SpaceTypeDepartment, HRBPUserID: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	company, err := service.CreateSpace(ctx, "公司", "", "writer", skillhub.SpaceSettings{Type: skillhub.SpaceTypeCompany})
	if err != nil {
		t.Fatal(err)
	}
	grantSkillRole(t, pool, "read-only", department.SpaceID, "read")
	if _, err := service.SetSpaceApprovalSubjects(ctx, department.SpaceID, "local", "", []string{"alice"}, []string{"review-one"}, true, "writer"); err != nil {
		t.Fatal(err)
	}
	spaces, err := service.ListAuthorizedSpaces(ctx, "writer")
	if err != nil {
		t.Fatal(err)
	}
	for _, space := range spaces {
		if space.SpaceID == company.SpaceID && (len(space.ReviewDepartments) != 1 || space.ReviewDepartments[0].HRBP == nil) {
			t.Fatalf("部门候选: %#v", space)
		}
	}
	upload := func(version string, ids []string) (skillhub.MutationResult, error) {
		return service.UploadVersion(ctx, skillhub.UploadVersionInput{SpaceID: company.SpaceID, ReviewDepartmentIDs: ids, Version: version, CreatedBy: "writer", UploadedByUserID: "writer", Origin: "app_upload", Package: bytes.NewReader(skillRolePackage(t))})
	}
	if _, err := upload("1", nil); !errors.Is(err, skillhub.ErrReviewDepartmentRequired) {
		t.Fatalf("未选部门: %v", err)
	}
	if _, err := upload("1", []string{department.SpaceID}); !errors.Is(err, skillhub.ErrReviewDepartmentRequired) {
		t.Fatalf("只选一个部门应拒绝上传: %v", err)
	}
	second, err := service.CreateSpace(ctx, "研发部", "", "writer", skillhub.SpaceSettings{Type: skillhub.SpaceTypeDepartment})
	if err != nil {
		t.Fatal(err)
	}
	grantSkillRole(t, pool, "read-only", second.SpaceID, "read")
	if _, err := service.SetSpaceApprovalSubjects(ctx, second.SpaceID, "local", "", []string{"alice"}, nil, true, "writer"); err != nil {
		t.Fatal(err)
	}
	result, err := upload("1", []string{department.SpaceID, second.SpaceID})
	if err != nil {
		t.Fatal(err)
	}
	id := result.ApprovalRequestID
	if id == "" {
		t.Fatal("未创建公司审批")
	}
	_ = reviewInputForTest(ctx, service, pool, result.Skill.SkillID, result.Version.VersionID)
	item, detail, err := service.GetPersonalApproval(ctx, "carol", id)
	if err != nil || !item.CanProcess || detail.Versions[0].LocalApproval.Total != 3 {
		t.Fatalf("HRBP 查看审批: %#v %#v %v", item, detail, err)
	}
	if err := service.CheckSpaceRead(ctx, "carol", company.SpaceID); err == nil {
		t.Fatal("公司空间权限被扩大")
	}
	if _, _, err := service.GetPersonalApproval(ctx, "disabled", id); !errors.Is(err, skillhub.ErrNotFound) {
		t.Fatalf("无关账户读取审批: %v", err)
	}
	if _, err := service.UpdateSpace(ctx, department.SpaceID, department.Name, "", "writer", skillhub.SpaceSettings{Type: skillhub.SpaceTypeDepartment}); err != nil {
		t.Fatal(err)
	}
	for i, user := range []string{"alice", "bob", "carol"} {
		score := 3
		version, err := service.ReviewVersion(ctx, result.Skill.SkillID, result.Version.VersionID, user, true, "", skillhub.ReviewInput{RequestID: id, Scores: &skillhub.ReviewScores{ScenarioValue: &score, ResultEffectiveness: &score, EaseOfUse: &score, ReuseValue: &score}})
		if err != nil {
			t.Fatal(err)
		}
		if (i == 2) != (version.ApprovalStatus == "approved") {
			t.Fatalf("会签未全员通过: %#v", version)
		}
	}
	if _, err := service.SetCurrentVersion(ctx, result.Skill.SkillID, result.Version.VersionID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ClearCurrentVersion(ctx, result.Skill.SkillID); err != nil {
		t.Fatal(err)
	}
	row, _, err := store.ContributionDetail(ctx, result.Skill.SkillID, "")
	if err != nil || row.SpaceType != skillhub.SpaceTypeCompany || row.SpaceName != company.Name {
		t.Fatalf("贡献记录空间信息: %#v %v", row, err)
	}
	if _, err := service.SetSpaceApprovers(ctx, company.SpaceID, "local", "", nil, true, "writer"); !errors.Is(err, skillhub.ErrInvalidRequest) {
		t.Fatalf("公司空间允许配置审批: %v", err)
	}
}
