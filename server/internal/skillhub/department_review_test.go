package skillhub

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestCompanyDepartmentReviewAndHRBPSnapshots(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	store.SetApprovalRoleLookup(func(context.Context, string) (ApprovalRole, []Approver, error) {
		return ApprovalRole{RoleID: "reviewers"}, []Approver{{UserID: "alice"}, {UserID: "bob"}}, nil
	})
	service := NewService(Config{Store: store, PackageRoot: t.TempDir()})
	create := func(name, kind, hrbp string) SpaceSummary {
		t.Helper()
		item, err := service.CreateSpace(ctx, name, "", "writer", SpaceSettings{Type: kind, HRBPUserID: hrbp})
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	department := create("市场部", SpaceTypeDepartment, "bp")
	second := create("研发部", SpaceTypeDepartment, "")
	company := create("公司", SpaceTypeCompany, "")
	for _, item := range []SpaceSummary{department, second} {
		if _, err := service.SetSpaceMember(ctx, item.SpaceID, "alice", []string{SpaceActionRead}, "writer", false); err != nil {
			t.Fatal(err)
		}
		if _, err := service.SetSpaceApprovalSubjects(ctx, item.SpaceID, "local", "", []string{"alice"}, []string{"reviewers"}, true, "writer"); err != nil {
			t.Fatal(err)
		}
	}
	upload := func(space, name, number string, ids []string) (MutationResult, error) {
		return service.UploadVersion(ctx, UploadVersionInput{SpaceID: space, ReviewDepartmentIDs: ids, Version: number, CreatedBy: "writer", UploadedByUserID: "writer", Origin: "app_upload", Package: bytes.NewReader(buildTestZIP(t, []testZIPEntry{{name: "SKILL.md", body: validSkillMD(name)}}))})
	}
	if _, err := upload(company.SpaceID, "company", "1", nil); !errors.Is(err, ErrReviewDepartmentRequired) {
		t.Fatalf("未选部门: %v", err)
	}
	if _, err := upload(company.SpaceID, "company", "1", []string{DefaultSpaceID}); !errors.Is(err, ErrReviewDepartmentRequired) {
		t.Fatalf("普通空间作为部门: %v", err)
	}
	if _, err := service.SetSpaceApprovers(ctx, company.SpaceID, "local", "", []string{"alice"}, true, "writer"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("公司直接配置审核人: %v", err)
	}
	local, err := upload(department.SpaceID, "department", "1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if request := store.currentLocalLocked(local.Version, department.SpaceID); len(request.Decisions) != 2 {
		t.Fatalf("部门审核加入了 HRBP: %#v", request)
	}
	if _, err := store.MoveSkillsToSpace(ctx, []string{local.Skill.SkillID}, company.SpaceID, local.Version.CreatedAt); !errors.Is(err, ErrReviewDepartmentRequired) {
		t.Fatalf("公司空间移动未拒绝: %v", err)
	}
	result, err := upload(company.SpaceID, "company", "1", []string{department.SpaceID, second.SpaceID})
	if err != nil {
		t.Fatal(err)
	}
	input := reviewInputForTest(ctx, service, result.Skill.SkillID, result.Version.VersionID)
	if _, err := service.UpdateSpace(ctx, department.SpaceID, department.Name, "", "writer", SpaceSettings{Type: SpaceTypeDepartment, HRBPUserID: "new-bp"}); err != nil {
		t.Fatal(err)
	}
	request := store.currentLocalLocked(result.Version, company.SpaceID)
	if len(request.Decisions) != 3 || len(request.ReviewDepartments) != 2 || request.ReviewDepartments[0].HRBP == nil && request.ReviewDepartments[1].HRBP == nil {
		t.Fatalf("名单未去重或缺少部门: %#v", request)
	}
	if _, ok := request.Decisions["bp"]; !ok {
		t.Fatal("已提交的 HRBP 被改写")
	}
	if _, _, err := service.GetPersonalApproval(ctx, "bp", request.ID); err != nil {
		t.Fatalf("HRBP 无公司空间授权无法查看本次审批: %v", err)
	}
	if _, _, err := service.GetPersonalApproval(ctx, "other", request.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("无关用户读取审批: %v", err)
	}
	if err := service.CheckSpaceRead(ctx, "bp", company.SpaceID); err == nil {
		t.Fatal("审批关联不应授予整个公司空间访问权")
	}
	for i, person := range []string{"alice", "bob", "bp"} {
		version, err := service.ReviewVersion(ctx, result.Skill.SkillID, result.Version.VersionID, person, true, "", input)
		if err != nil {
			t.Fatal(err)
		}
		if (i == 2) != (version.ApprovalStatus == "approved") {
			t.Fatalf("未全员通过即完成: %#v", version)
		}
	}
	if _, err := service.SetCurrentVersion(ctx, result.Skill.SkillID, result.Version.VersionID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ClearCurrentVersion(ctx, result.Skill.SkillID); err != nil {
		t.Fatal(err)
	}
	if len(store.localApprovals[result.Version.VersionID]) != 1 {
		t.Fatal("部门变更重置了已通过的公司审批")
	}
	row, _, err := service.store.(ContributionStore).ContributionDetail(ctx, result.Skill.SkillID, "")
	if err != nil || row.SpaceType != SpaceTypeCompany || row.SpaceName != company.Name {
		t.Fatalf("贡献空间信息: %#v %v", row, err)
	}
}
