package server

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/krillinai/Clawee/server/internal/rbac"
	"github.com/krillinai/Clawee/server/internal/skillhub"
)

func handleSkillTagList(service *skillhub.Service, permissions *rbac.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := service.ListTags(c.Request.Context())
		if err != nil {
			skillError(c, err)
			return
		}
		response := itemsResponse(items)
		if permissions != nil {
			response["meta"] = gin.H{"can_edit_skill_tags": canManageSkillTags(c, permissions)}
		}
		c.JSON(http.StatusOK, response)
	}
}

func canManageSkillTags(c *gin.Context, permissions *rbac.Service) bool {
	account, ok := currentAccount(c)
	if !ok || permissions == nil {
		return false
	}
	allowed, err := permissions.HasPermission(c.Request.Context(), account.UserID, rbac.PermissionSkillManage)
	return err == nil && allowed
}

func handleSkillTagSave(service *skillhub.Service, create bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var request skillhub.Tag
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
		if decodeSkillJSON(c, &request) != nil || (strings.TrimSpace(request.TagID) == "") != create {
			skillError(c, skillhub.ErrInvalidRequest)
			return
		}
		item, err := service.SaveTag(c.Request.Context(), request.TagID, request.Name)
		if err != nil {
			skillError(c, err)
			return
		}
		if create {
			c.JSON(http.StatusCreated, item)
			return
		}
		c.JSON(http.StatusOK, item)
	}
}

func handleSkillTagAssignments(service *skillhub.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var request struct {
			SkillID string   `json:"skill_id"`
			TagIDs  []string `json:"tag_ids"`
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
		if decodeSkillJSON(c, &request) != nil || request.TagIDs == nil || strings.TrimSpace(request.SkillID) == "" {
			skillError(c, skillhub.ErrInvalidRequest)
			return
		}
		request.SkillID = strings.TrimSpace(request.SkillID)
		c.Set(skillIDKey, request.SkillID)
		account, _ := currentAccount(c)
		if err := service.SetSkillTags(c.Request.Context(), account.UserID, request.SkillID, request.TagIDs); err != nil {
			skillError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}
