package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"

	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/store"
	"HA-Cupbearer/internal/models"
	"github.com/gin-gonic/gin"
)

const operatorRequest = "distribution-operator-request"
const artifactPageSize = 25

type artifactResource struct {
	model.Resource
	StoredLocally bool `json:"stored_locally"`
}

type artifactVersion struct {
	Version     string             `json:"version"`
	PublishedAt string             `json:"published_at"`
	State       model.VersionState `json:"state"`
	Resources   []artifactResource `json:"resources"`
}

// ListArtifacts uses the node's own store and is mounted behind operator authentication.
func (s *Server) ListArtifacts(c *gin.Context) {
	c.Set(operatorRequest, true)
	projects := []string{}
	// Mirrors write new keyrings to the store without replacing the server's
	// startup snapshot.
	if envelope := s.store.Keyring(); envelope != nil {
		var keyring model.KeyringPayload
		if err := json.Unmarshal(envelope.Payload, &keyring); err != nil {
			abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
			return
		}
		projects = slices.Sorted(maps.Keys(keyring.Projects))
	}

	data := gin.H{"projects": projects, "versions": []artifactVersion{}, "next_cursor": ""}
	project, channel := c.Query("project"), c.Query("channel")
	if project == "" && channel == "" && c.Query("cursor") == "" {
		operatorSuccess(c, models.Msg("dist_projects_listed", "distribution projects listed", nil), data)
		return
	}
	if !projectNameRe.MatchString(project) || !store.ValidChannel(channel) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_artifact_query_required", "valid project and channel are required", map[string]any{"project": project, "channel": channel}))
		return
	}

	var cursor int64
	if value := c.Query("cursor"); value != "" {
		var err error
		cursor, err = strconv.ParseInt(value, 10, 64)
		if err != nil || cursor < 1 {
			abortMsg(c, http.StatusBadRequest, models.Msg("dist_artifact_cursor_invalid", "invalid artifact catalog cursor", map[string]any{"cursor": value}))
			return
		}
	}
	records, err := s.store.ListVersions(project, channel)
	if err != nil {
		abortMsg(c, http.StatusInternalServerError, internalErrorMessage(err))
		return
	}
	versions := make([]artifactVersion, 0, artifactPageSize)
	var lastSeq int64
	for _, record := range records {
		m := record.Manifest
		if cursor > 0 && m.Seq >= cursor {
			continue
		}
		if len(versions) == artifactPageSize {
			data["next_cursor"] = strconv.FormatInt(lastSeq, 10)
			break
		}
		resources := make([]artifactResource, 0, len(m.Resources))
		for _, resource := range m.Resources {
			resources = append(resources, artifactResource{Resource: resource, StoredLocally: s.store.HasBlob(resource.Digest)})
		}
		versions = append(versions, artifactVersion{Version: m.Version, PublishedAt: m.PublishedAt, State: record.State, Resources: resources})
		lastSeq = m.Seq
	}
	data["versions"] = versions
	operatorSuccess(c, models.Msg("dist_artifacts_listed", "distribution artifacts listed", map[string]any{"project": project, "channel": channel}), data)
}

// ChangeArtifactState applies the existing Grail maintenance operations with the
// same root role and admin Bearer credential checks as the distribution listener.
func (s *Server) ChangeArtifactState(c *gin.Context) {
	c.Set(operatorRequest, true)
	if !s.requireOrigin(c) || !s.requireAdmin(c) {
		return
	}
	ref := refOf(c)
	if !projectNameRe.MatchString(ref.Project) || !store.ValidChannel(ref.Channel) || !store.VersionRe.MatchString(ref.Version) {
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_artifact_ref_invalid", "invalid artifact version reference", map[string]any{"project": ref.Project, "channel": ref.Channel, "version": ref.Version}))
		return
	}
	switch c.Param("action") {
	case "yank":
		s.handleYank(c)
	case "unyank":
		s.handleUnyank(c)
	case "deprecate":
		s.handleDeprecate(c)
	case "cancel-deprecate":
		s.handleCancelDeprecate(c)
	default:
		abortMsg(c, http.StatusBadRequest, models.Msg("dist_maintenance_action_unknown", "unknown artifact maintenance action", map[string]any{"action": c.Param("action")}))
	}
}

// operatorSuccess 兼容扩展：既有 success/message/data 字段不变，
// 稳定消息键以 message_code/message_params 伴生字段下发。
func operatorSuccess(c *gin.Context, message models.Message, data gin.H) {
	operatorSuccessStatus(c, http.StatusOK, message, data)
}

// operatorSuccessStatus 同 operatorSuccess，可指定状态码（如 202）。
func operatorSuccessStatus(c *gin.Context, status int, message models.Message, data gin.H) {
	out := gin.H{"success": true, "message": message.Text, "data": data}
	if message.Code != "" {
		out["message_code"] = message.Code
		if len(message.Params) > 0 {
			out["message_params"] = message.Params
		}
	}
	c.JSON(status, out)
}

func artifactActionSuccess(c *gin.Context, data gin.H) {
	if c.GetBool(operatorRequest) {
		operatorSuccess(c, models.Msg("dist_artifact_state_updated", "artifact state updated", nil), data)
		return
	}
	c.JSON(http.StatusOK, data)
}

func artifactReferenced(c *gin.Context, refs []model.VersionRef) {
	const message = "version is referenced by lineage; cleanup refused"
	if c.GetBool(operatorRequest) {
		c.JSON(http.StatusConflict, gin.H{
			"success": false, "code": "distribution_version_referenced", "message": message,
			"message_code": "dist_version_referenced_by_lineage",
			"data":         gin.H{"referenced_by": refs},
		})
		return
	}
	c.JSON(http.StatusConflict, gin.H{
		"error": message, "code": "dist_version_referenced_by_lineage",
		"referenced_by": refs,
	})
}
