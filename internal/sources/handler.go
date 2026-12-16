package sources

import (
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/internal/response"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/utils"
)

type Handler struct {
	service *Service
	Config  *models.Config
}

func NewSourcesHandler(config *models.Config, service *Service) *Handler {
	return &Handler{
		service: service,
		Config:  config,
	}
}

func (h *Handler) CreateWeb(c *gin.Context) {
	user, ok := utils.GetUserClaims(c)
	if !ok {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}
	var req models.CreateWebSourceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errs.HandlerError(c, errs.ErrInvalidRequest)
		return
	}
	src, err := h.service.CreateWebSource(c.Request.Context(), user.TenantID, user.UserId, req)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}
	response.WriteSuccessResponse(c, "source created successfully", src)
}

func (h *Handler) List(c *gin.Context) {
	user, ok := utils.GetUserClaims(c)
	if !ok {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}

	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 {
		errs.HandlerError(c, errs.ErrInvalidRequest)
		return
	}

	limit, err := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if err != nil || limit < 1 {
		errs.HandlerError(c, errs.ErrInvalidRequest)
		return
	}

	if limit > 100 {
		limit = 100
	}

	out, total, err := h.service.ListSources(c.Request.Context(), user.TenantID, user.UserId, page, limit)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}

	pagination := response.BuildPaginationResponse(page, limit, total, len(out))

	response.WritePaginatedSuccessResponse(c, "sources fetched successfully", out, pagination)
}

func (h *Handler) Get(c *gin.Context) {
	user, ok := utils.GetUserClaims(c)
	if !ok {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}
	Id := c.Param("id")
	if Id == "" {
		errs.HandlerError(c, errs.ErrMissingSourceID)
		return
	}
	id, err := utils.ParseUUID(Id, "source id")
	if err != nil {
		errs.HandlerError(c, err)
		return
	}
	out, err := h.service.GetSource(c.Request.Context(), user.TenantID, user.UserId, id)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}
	response.WriteSuccessResponse(c, "source fetched successfully", out)
}

func (h *Handler) Remove(c *gin.Context) {
	user, ok := utils.GetUserClaims(c)
	if !ok {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}
	Id := c.Param("id")
	if Id == "" {
		errs.HandlerError(c, errs.ErrMissingSourceID)
		return
	}
	id, err := utils.ParseUUID(Id, "source id")
	if err != nil {
		errs.HandlerError(c, err)
		return
	}
	if err := h.service.DeleteSource(c.Request.Context(), user.TenantID, user.UserId, id); err != nil {
		errs.HandlerError(c, err)
		return
	}
	response.WriteEmptySuccessResponse(c, "source removed successfully")
}

func (h *Handler) Sync(c *gin.Context) {
	user, ok := utils.GetUserClaims(c)
	if !ok {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}
	Id := c.Param("id")
	if Id == "" {
		errs.HandlerError(c, errs.ErrMissingSyncRunID)
		return
	}
	id, err := utils.ParseUUID(Id, "sync run id")
	if err != nil {
		errs.HandlerError(c, err)
		return
	}
	runID, err := h.service.TriggerSync(c.Request.Context(), user.TenantID, user.UserId, id)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}
	response.WriteSuccessResponse(c, "triggered sync run successfully", runID)
}

func (h *Handler) Runs(c *gin.Context) {
	user, ok := utils.GetUserClaims(c)
	if !ok {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}
	Id := c.Param("id")
	if Id == "" {
		errs.HandlerError(c, errs.ErrMissingSyncRunID)
		return
	}
	id, err := utils.ParseUUID(Id, "source id")
	if err != nil {
		errs.HandlerError(c, err)
		return
	}

	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 {
		errs.HandlerError(c, errs.ErrInvalidRequest)
		return
	}

	limit, err := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if err != nil || limit < 1 {
		errs.HandlerError(c, errs.ErrInvalidRequest)
		return
	}

	if limit > 100 {
		limit = 100
	}

	out, total, err := h.service.ListRuns(c.Request.Context(), user.TenantID, user.UserId, id, page, limit)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}

	pagination := response.BuildPaginationResponse(page, limit, total, len(out))

	response.WritePaginatedSuccessResponse(c, "sync runs fetched successfully", out, pagination)
}

func (h *Handler) CreateDatabase(c *gin.Context) {
	user, ok := utils.GetUserClaims(c)
	if !ok {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}

	var req models.CreateDatabaseSourceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errs.HandlerError(c, errs.ErrInvalidRequest)
		return
	}

	src, runID, err := h.service.CreateDatabaseSource(c.Request.Context(), user.TenantID, user.UserId, req)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}

	response.WriteSuccessResponse(c, "database source created successfully", gin.H{
		"source":      src,
		"sync_run_id": runID,
	})
}
