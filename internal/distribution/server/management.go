package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"

	"HA-Cupbearer/internal/distribution/model"
	"HA-Cupbearer/internal/distribution/store"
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
			abort(c, http.StatusInternalServerError, err.Error())
			return
		}
		projects = slices.Sorted(maps.Keys(keyring.Projects))
	}

	data := gin.H{"projects": projects, "versions": []artifactVersion{}, "next_cursor": ""}
	project, channel := c.Query("project"), c.Query("channel")
	if project == "" && channel == "" && c.Query("cursor") == "" {
		operatorSuccess(c, "distribution projects listed", data)
		return
	}
	if !projectNameRe.MatchString(project) || !store.ValidChannel(channel) {
		abort(c, http.StatusBadRequest, "valid project and channel are required")
		return
	}

	var cursor int64
	if value := c.Query("cursor"); value != "" {
		var err error
		cursor, err = strconv.ParseInt(value, 10, 64)
		if err != nil || cursor < 1 {
			abort(c, http.StatusBadRequest, "invalid artifact catalog cursor")
			return
		}
	}
	records, err := s.store.ListVersions(project, channel)
	if err != nil {
		abort(c, http.StatusInternalServerError, err.Error())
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
	operatorSuccess(c, "distribution artifacts listed", data)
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
		abort(c, http.StatusBadRequest, "invalid artifact version reference")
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
		abort(c, http.StatusBadRequest, "unknown artifact maintenance action")
	}
}

func operatorSuccess(c *gin.Context, message string, data gin.H) {
	c.JSON(http.StatusOK, gin.H{"success": true, "message": message, "data": data})
}

func artifactActionSuccess(c *gin.Context, data gin.H) {
	if c.GetBool(operatorRequest) {
		operatorSuccess(c, "artifact state updated", data)
		return
	}
	c.JSON(http.StatusOK, data)
}

func artifactReferenced(c *gin.Context, refs []model.VersionRef) {
	const message = "version is referenced by lineage; cleanup refused"
	if c.GetBool(operatorRequest) {
		c.JSON(http.StatusConflict, gin.H{
			"success": false, "code": "distribution_version_referenced", "message": message,
			"data": gin.H{"referenced_by": refs},
		})
		return
	}
	c.JSON(http.StatusConflict, gin.H{"error": message, "referenced_by": refs})
}
