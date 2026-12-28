package skillhub

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type departmentReviewStore interface {
	ListReviewDepartments(context.Context) ([]ReviewDepartment, error)
}

// 部门只是审核名单来源，不授予公司空间的读写权限。
func (s *Service) attachReviewDepartments(ctx context.Context, spaces []Space) error {
	for i := range spaces {
		if spaces[i].Type != SpaceTypeCompany {
			continue
		}
		store, ok := s.store.(departmentReviewStore)
		if !ok {
			return ErrInvalidRequest
		}
		departments, err := store.ListReviewDepartments(ctx)
		if err != nil {
			return err
		}
		spaces[i].ReviewDepartments = departments
	}
	return nil
}

func selectReviewDepartments(ids []string, candidates []ReviewDepartment) ([]ReviewDepartment, []Approver, error) {
	if len(ids) < 2 {
		return nil, nil, ErrReviewDepartmentRequired
	}
	selected := map[string]bool{}
	for _, id := range ids {
		if id == "" || strings.TrimSpace(id) != id || selected[id] {
			return nil, nil, ErrInvalidRequest
		}
		selected[id] = true
	}
	departments := []ReviewDepartment{}
	people := map[string]Approver{}
	for _, department := range candidates {
		if !selected[department.SpaceID] {
			continue
		}
		departments = append(departments, department)
		for _, person := range department.Approvers {
			people[person.UserID] = person
		}
		if department.HRBP != nil {
			people[department.HRBP.UserID] = *department.HRBP
		}
	}
	if len(departments) != len(ids) {
		return nil, nil, ErrReviewDepartmentRequired
	}
	approvers := make([]Approver, 0, len(people))
	for _, person := range people {
		approvers = append(approvers, person)
	}
	sort.Slice(approvers, func(i, j int) bool { return approvers[i].UserID < approvers[j].UserID })
	return departments, approvers, nil
}

func (s *MemoryStore) reviewDepartmentsLocked(ctx context.Context) []ReviewDepartment {
	items := []ReviewDepartment{}
	for _, space := range s.spaces {
		if space.Type != SpaceTypeDepartment || space.ApprovalProvider != "local" {
			continue
		}
		people, err := s.resolveLocalApproversLocked(ctx, space)
		if err != nil || len(people) == 0 {
			continue
		}
		item := ReviewDepartment{SpaceID: space.SpaceID, Name: space.Name, Approvers: people}
		if space.HRBPUserID != "" {
			if s.aiIdentityLookup != nil && s.aiIdentityLookup(ctx, space.HRBPUserID, "") != nil {
				continue
			}
			item.HRBP = &Approver{UserID: space.HRBPUserID, Name: space.HRBPName}
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].SpaceID < items[j].SpaceID })
	return items
}

func (s *MemoryStore) ListReviewDepartments(ctx context.Context) ([]ReviewDepartment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reviewDepartmentsLocked(ctx), nil
}

func readReviewDepartments(ctx context.Context, reader approvalReader, ids []string, lock bool) ([]ReviewDepartment, error) {
	query := `SELECT sp.space_id,sp.name,COALESCE(sp.hrbp_user_id,''),
COALESCE(NULLIF(bp.name,''),NULLIF(bp.email,''),NULLIF(bp.phone,''),bp.user_id,''),
COALESCE((SELECT json_agg(json_build_object('user_id',a.user_id,'name',COALESCE(NULLIF(a.name,''),NULLIF(a.email,''),NULLIF(a.phone,''),a.user_id)) ORDER BY a.user_id)
FROM accounts a JOIN (
SELECT user_id FROM approval_config_approvers WHERE scope_type='skill_space' AND scope_id=sp.space_id
UNION SELECT ar.user_id FROM approval_config_roles c JOIN effective_account_roles ar ON ar.role_id=c.role_id WHERE c.scope_type='skill_space' AND c.scope_id=sp.space_id
) resolved ON resolved.user_id=a.user_id WHERE a.status='active'),'[]'::json)
FROM skill_spaces sp LEFT JOIN accounts bp ON bp.user_id=sp.hrbp_user_id AND bp.status='active'
WHERE sp.space_type='department' AND sp.approval_provider='local'
AND (sp.hrbp_user_id IS NULL OR bp.user_id IS NOT NULL) AND (cardinality($1::text[])=0 OR sp.space_id=ANY($1))
ORDER BY sp.space_id`
	if lock {
		query += ` FOR SHARE OF sp`
	}
	if ids == nil {
		ids = []string{}
	}
	rows, err := reader.Query(ctx, query, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ReviewDepartment{}
	for rows.Next() {
		var item ReviewDepartment
		var hrbpID, hrbpName string
		var people []byte
		if err := rows.Scan(&item.SpaceID, &item.Name, &hrbpID, &hrbpName, &people); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(people, &item.Approvers); err != nil {
			return nil, err
		}
		if len(item.Approvers) == 0 {
			continue
		}
		if hrbpID != "" {
			item.HRBP = &Approver{UserID: hrbpID, Name: hrbpName}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *PostgresStore) ListReviewDepartments(ctx context.Context) ([]ReviewDepartment, error) {
	return readReviewDepartments(ctx, s.pool, nil, false)
}

func createCompanyLocalRequest(ctx context.Context, tx pgx.Tx, versionID, spaceID, digest string, ids []string, now time.Time, requestID *string) error {
	candidates, err := readReviewDepartments(ctx, tx, ids, true)
	if err != nil {
		return err
	}
	departments, people, err := selectReviewDepartments(ids, candidates)
	if err != nil {
		return err
	}
	snapshot, err := json.Marshal(departments)
	if err != nil {
		return err
	}
	id := newID("approval")
	if _, err := tx.Exec(ctx, `INSERT INTO approval_requests(id,business_type,business_id,action,scope_type,scope_id,content_digest,status,created_at,scoring_standard_version,review_departments)
VALUES($1,'skill_version',$2,'publish','skill_space',$3,$4,'pending',$5,'manual-v1',$6)`, id, versionID, spaceID, digest, now, snapshot); err != nil {
		return err
	}
	for _, person := range people {
		if _, err := tx.Exec(ctx, `INSERT INTO approval_request_approvers(request_id,user_id,status) VALUES($1,$2,'pending')`, id, person.UserID); err != nil {
			return err
		}
	}
	*requestID = id
	return createAIRequest(ctx, tx, id, versionID, spaceID, now)
}
