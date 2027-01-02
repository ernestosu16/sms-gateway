package api

import (
	"errors"
	"log"
	"net/http"

	"github.com/mattboston/sms-gateway/internal/models"
	"github.com/mattboston/sms-gateway/internal/update"
)

// UpdateHandler reports new releases and installs them.
type UpdateHandler struct {
	updater *update.Updater
}

// NewUpdateHandler creates an UpdateHandler.
func NewUpdateHandler(updater *update.Updater) *UpdateHandler {
	return &UpdateHandler{updater: updater}
}

// HandleGetUpdates reports the newest release and the state of an installation.
//
// @Summary      Check for updates
// @Description  Compares the running version with the newest GitHub release and reports the progress of an installation. GitHub's answer is cached for an hour. Admin only.
// @Tags         Updates
// @Produce      json
// @Param        refresh  query     bool  false  "Ask GitHub now instead of using the cached answer"
// @Success      200      {object}  update.Status
// @Failure      401      {object}  models.ErrorResponse
// @Failure      403      {object}  models.ErrorResponse
// @Security     BearerAuth
// @Router       /api/v1/updates [get]
func (h *UpdateHandler) HandleGetUpdates(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.updater.Status(r.Context(), r.URL.Query().Get("refresh") == "true"))
}

// HandleInstallUpdate starts installing the newest release.
//
// @Summary      Install the newest release
// @Description  Downloads and verifies the newest release in the background, backs up a SQLite database, replaces the binary and restarts the server. Poll GET /api/v1/updates for the outcome. Only Linux installations outside containers can update themselves. Admin only.
// @Tags         Updates
// @Produce      json
// @Success      202  {object}  models.UpdateResponse
// @Failure      401  {object}  models.ErrorResponse
// @Failure      403  {object}  models.ErrorResponse
// @Failure      409  {object}  models.ErrorResponse
// @Failure      502  {object}  models.ErrorResponse
// @Security     BearerAuth
// @Router       /api/v1/updates/install [post]
func (h *UpdateHandler) HandleInstallUpdate(w http.ResponseWriter, r *http.Request) {
	version, err := h.updater.Install(r.Context())
	switch {
	case errors.Is(err, update.ErrBlocked):
		writeError(w, http.StatusConflict, "update_not_supported", err.Error())
	case errors.Is(err, update.ErrInProgress):
		writeError(w, http.StatusConflict, "update_in_progress", err.Error())
	case errors.Is(err, update.ErrUpToDate):
		writeError(w, http.StatusConflict, "update_not_available", err.Error())
	case errors.Is(err, update.ErrCheck):
		writeError(w, http.StatusBadGateway, "update_check_failed", err.Error())
	case err != nil:
		log.Printf("update: %v", err)
		writeInternalError(w, "failed to install the update")
	default:
		log.Printf("Update to %s requested by user %s", version, GetUserFromContext(r.Context()).UserID)
		writeJSON(w, http.StatusAccepted, models.UpdateResponse{Version: version})
	}
}
