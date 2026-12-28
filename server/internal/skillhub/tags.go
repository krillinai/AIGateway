package skillhub

import (
	"context"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

var (
	ErrTagNameConflict     = errors.New("skill tag name already exists")
	ErrTagNotFound         = errors.New("skill tag not found")
	ErrTagsOnExistingSkill = errors.New("skill tags can only be selected on the first upload")
)

type Tag struct {
	TagID string `json:"tag_id"`
	Name  string `json:"name"`
}

type ExistingSkillUploadError struct {
	SkillID string `json:"skill_id"`
	Name    string `json:"name"`
	Tags    []Tag  `json:"tags"`
}

func (*ExistingSkillUploadError) Error() string { return "existing skill upload requires confirmation" }

func (s *Service) ListTags(ctx context.Context) ([]Tag, error) {
	return s.store.ListTags(ctx)
}

func (s *Service) SaveTag(ctx context.Context, id, name string) (Tag, error) {
	id, name = strings.TrimSpace(id), strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 50 || strings.ContainsRune(name, 0) {
		return Tag{}, ErrInvalidRequest
	}
	create := id == ""
	if create {
		id = newID("skilltag")
	}
	tag := Tag{TagID: id, Name: name}
	return tag, s.store.SaveTag(ctx, tag, create)
}

func (s *Service) SetSkillTags(ctx context.Context, userID, skillID string, tagIDs []string) error {
	userID, skillID = strings.TrimSpace(userID), strings.TrimSpace(skillID)
	ids, err := normalizeTagIDs(tagIDs)
	if err != nil || skillID == "" || userID == "" {
		return ErrInvalidRequest
	}
	return s.store.SetSkillTags(ctx, userID, skillID, ids)
}

func normalizeTagIDs(ids []string) ([]string, error) {
	var result []string
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || len(id) > 64 || strings.ContainsRune(id, 0) {
			return nil, ErrInvalidRequest
		}
		if !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}
	return result, nil
}

func (s *Service) attachAdminTags(ctx context.Context, items []Skill) error {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.SkillID)
	}
	tags, err := s.store.TagsBySkill(ctx, ids)
	if err == nil {
		for index := range items {
			items[index].Tags = tags[items[index].SkillID]
		}
	}
	return err
}

func (s *Service) AttachPublishedTags(ctx context.Context, items []PublishedItem) error {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.SkillID)
	}
	tags, err := s.store.TagsBySkill(ctx, ids)
	if err == nil {
		for index := range items {
			items[index].Tags = tags[items[index].SkillID]
		}
	}
	return err
}

func (s *Service) SkillTags(ctx context.Context, skillID string) ([]Tag, error) {
	tags, err := s.store.TagsBySkill(ctx, []string{skillID})
	return tags[skillID], err
}

func (s *MemoryStore) ListTags(_ context.Context) ([]Tag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := make([]Tag, 0, len(s.tags))
	for _, tag := range s.tags {
		items = append(items, tag)
	}
	sortTags(items)
	return items, nil
}

func (s *MemoryStore) SaveTag(_ context.Context, tag Tag, create bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tags[tag.TagID]; !exists && !create {
		return ErrTagNotFound
	}
	for _, current := range s.tags {
		if current.Name == tag.Name && current.TagID != tag.TagID {
			return ErrTagNameConflict
		}
	}
	s.tags[tag.TagID] = tag
	return nil
}

func (s *MemoryStore) SetSkillTags(_ context.Context, userID, skillID string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if skill, exists := s.skills[skillID]; !exists || !s.hasAccessLocked(userID, skill.SpaceID, SpaceActionRead) {
		return ErrNotFound
	}
	return s.setSkillTagsLocked(skillID, ids)
}

func (s *MemoryStore) setSkillTagsLocked(skillID string, ids []string) error {
	for _, id := range ids {
		if _, exists := s.tags[id]; !exists {
			return ErrTagNotFound
		}
	}
	if len(ids) == 0 {
		delete(s.skillTagIDs, skillID)
	} else {
		s.skillTagIDs[skillID] = append([]string(nil), ids...)
	}
	return nil
}

func (s *MemoryStore) TagsBySkill(_ context.Context, skillIDs []string) (map[string][]Tag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := make(map[string][]Tag)
	for _, skillID := range skillIDs {
		items[skillID] = s.skillTagsLocked(skillID)
	}
	return items, nil
}

func (s *MemoryStore) skillTagsLocked(skillID string) []Tag {
	var tags []Tag
	for _, tagID := range s.skillTagIDs[skillID] {
		tags = append(tags, s.tags[tagID])
	}
	sortTags(tags)
	return tags
}

func sortTags(tags []Tag) {
	sort.Slice(tags, func(left, right int) bool { return tags[left].Name < tags[right].Name })
}

func (s *PostgresStore) ListTags(ctx context.Context) ([]Tag, error) {
	rows, err := s.pool.Query(ctx, `SELECT tag_id, name FROM skill_tags ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Tag, error) {
		var item Tag
		err := row.Scan(&item.TagID, &item.Name)
		return item, err
	})
}

func (s *PostgresStore) SaveTag(ctx context.Context, tag Tag, create bool) error {
	query := `UPDATE skill_tags SET name=$2 WHERE tag_id=$1`
	if create {
		query = `INSERT INTO skill_tags (tag_id, name) VALUES ($1,$2)`
	}
	result, err := s.pool.Exec(ctx, query, tag.TagID, tag.Name)
	if errors.Is(mapStoreError(err), ErrConflict) {
		return ErrTagNameConflict
	}
	if err == nil && result.RowsAffected() == 0 {
		return ErrTagNotFound
	}
	return err
}

func (s *PostgresStore) SetSkillTags(ctx context.Context, userID, skillID string, tagIDs []string) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var spaceID string
	if err := tx.QueryRow(ctx, `SELECT space_id FROM skills WHERE skill_id=$1 FOR UPDATE`, skillID).Scan(&spaceID); err != nil {
		return mapNotFound(err)
	}
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM effective_data_resource_permissions WHERE resource_type='skill_space' AND resource_id=$1 AND user_id=$2 AND action=$3)`, spaceID, userID, SpaceActionRead).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return ErrNotFound
	}
	if err := replaceSkillTags(ctx, tx, skillID, tagIDs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func replaceSkillTags(ctx context.Context, tx pgx.Tx, skillID string, tagIDs []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM skill_tag_assignments WHERE skill_id=$1`, skillID); err != nil {
		return err
	}
	if len(tagIDs) > 0 {
		return insertSkillTags(ctx, tx, skillID, tagIDs)
	}
	return nil
}

func insertSkillTags(ctx context.Context, tx pgx.Tx, skillID string, tagIDs []string) error {
	result, err := tx.Exec(ctx, `INSERT INTO skill_tag_assignments (skill_id, tag_id) SELECT $1, tag_id FROM skill_tags WHERE tag_id=ANY($2::text[])`, skillID, tagIDs)
	if err == nil && result.RowsAffected() != int64(len(tagIDs)) {
		return ErrTagNotFound
	}
	return err
}

func (s *PostgresStore) TagsBySkill(ctx context.Context, skillIDs []string) (map[string][]Tag, error) {
	return tagsBySkill(ctx, s.pool.Query, skillIDs)
}

func tagsBySkill(ctx context.Context, query func(context.Context, string, ...any) (pgx.Rows, error), skillIDs []string) (map[string][]Tag, error) {
	items := make(map[string][]Tag)
	if len(skillIDs) == 0 {
		return items, nil
	}
	rows, err := query(ctx, `SELECT a.skill_id, t.tag_id, t.name FROM skill_tag_assignments a JOIN skill_tags t USING (tag_id) WHERE a.skill_id=ANY($1::text[]) ORDER BY t.name`, skillIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var skillID string
		var tag Tag
		if err := rows.Scan(&skillID, &tag.TagID, &tag.Name); err != nil {
			return nil, err
		}
		items[skillID] = append(items[skillID], tag)
	}
	return items, rows.Err()
}
