// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/dao"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/plugin"
	"github.com/tencentcloud/CubeSandbox/cubelog"
	"gorm.io/gorm"
)

// ─── Request / response types ───────────────────────────────────────────────

// CreateVolumeReq is the JSON body expected by POST /cube/volume.
type CreateVolumeReq struct {
	// Name is the human-readable label for the new volume. Required.
	Name string `json:"name"`
	// Driver is the plugin name to use (e.g. "cos"). Optional;
	// defaults to the first registered plugin when empty.
	Driver string `json:"driver,omitempty"`
}

// VolumeItem is the serialised form of a volume returned to the caller.
type VolumeItem struct {
	VolumeID  string `json:"volumeID"`
	Name      string `json:"name"`
	Driver    string `json:"driver"`
	Token     string `json:"token,omitempty"`
	RefCount  int64  `json:"refCount"`
	CreatedAt int64  `json:"createdAt"`
}

// listVolumesRes is the response body for GET /cube/volume.
type listVolumesRes struct {
	Ret     *types.Ret   `json:"ret,omitempty"`
	Volumes []VolumeItem `json:"volumes"`
}

// singleVolumeRes is the response body for POST /cube/volume and
// GET /cube/volume/{id}.
type singleVolumeRes struct {
	Ret    *types.Ret  `json:"ret,omitempty"`
	Volume *VolumeItem `json:"volume,omitempty"`
}

// deleteVolumeRes is the response body for DELETE /cube/volume/{id}.
type deleteVolumeRes struct {
	Ret      *types.Ret `json:"ret,omitempty"`
	VolumeID string     `json:"volumeID,omitempty"`
}

// ─── Helpers ────────────────────────────────────────────────────────────────

func retOK() *types.Ret { return &types.Ret{RetCode: 0, RetMsg: "ok"} }

// volErr builds an error Ret using a standard errorcode and records the same
// code on the request trace, so CubeAPI can map it to the correct HTTP status
// (e.g. NotFound→404, Conflict→409, MasterParamsError→400) instead of treating
// every failure as an internal error.
func volErr(rt *CubeLog.RequestTrace, code errorcode.ErrorCode, msg string) *types.Ret {
	rt.RetCode = int64(code)
	return &types.Ret{RetCode: int(code), RetMsg: msg}
}

// volumeItemFromRecord converts a DB row to the wire type.
func volumeItemFromRecord(r *models.VolumeRecord) VolumeItem {
	return VolumeItem{
		VolumeID:  r.VolumeID,
		Name:      r.Name,
		Driver:    r.Driver,
		Token:     r.Token,
		RefCount:  r.RefCount,
		CreatedAt: r.CreatedAt.Unix(),
	}
}

// extractVolumeID parses the tail segment from a path like /cube/volume/{id}.
func extractVolumeID(path string) string {
	// filepath.Clean normalises any trailing slash; then strip the volume prefix.
	base := filepath.Base(path)
	return base
}

// isVolumeIDPath returns true when path looks like /cube/volume/<id> (with a
// non-empty, non-"volume" tail segment).
func isVolumeIDPath(path string) bool {
	prefix := actionURI(VolumeAction)
	if !strings.HasPrefix(path, prefix+"/") {
		return false
	}
	tail := strings.TrimPrefix(path, prefix+"/")
	return tail != "" && !strings.Contains(tail, "/")
}

// ─── Dispatch ───────────────────────────────────────────────────────────────

// handleVolumeCollectionAction services POST and GET on /cube/volume.
func handleVolumeCollectionAction(w http.ResponseWriter, r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	switch r.Method {
	case http.MethodGet:
		return handleListVolumes(w, r, rt)
	case http.MethodPost:
		return handleCreateVolume(w, r, rt)
	default:
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "method not allowed")}
	}
}

// handleVolumeResourceAction services GET and DELETE on /cube/volume/{id}.
func handleVolumeResourceAction(w http.ResponseWriter, r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	switch r.Method {
	case http.MethodGet:
		return handleGetVolume(w, r, rt)
	case http.MethodDelete:
		return handleDeleteVolume(w, r, rt)
	default:
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "method not allowed")}
	}
}

// ─── Handlers ───────────────────────────────────────────────────────────────

// handleListVolumes implements GET /cube/volume
func handleListVolumes(_ http.ResponseWriter, r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	var records []models.VolumeRecord
	if err := dao.Default().
		WithContext(r.Context()).
		Where("deleted_at IS NULL").
		Find(&records).Error; err != nil {
		return &listVolumesRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db error: "+err.Error()), Volumes: []VolumeItem{}}
	}
	items := make([]VolumeItem, 0, len(records))
	for i := range records {
		items = append(items, volumeItemFromRecord(&records[i]))
	}
	rt.RetCode = 0
	return &listVolumesRes{Ret: retOK(), Volumes: items}
}

// handleCreateVolume implements POST /cube/volume
func handleCreateVolume(_ http.ResponseWriter, r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	var req CreateVolumeReq
	if err := common.GetBodyReq(r, &req); err != nil {
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "invalid request: "+err.Error())}
	}

	// Unify name and volume_id:
	// - If caller supplies a name, use it as both the human label AND the stable ID.
	// - If caller omits a name, generate a UUIDv4 and use it for both fields.
	// This ensures VolumeSpec.name (forwarded to CubeMaster during sandbox create)
	// can be used directly as the volume_id lookup key.
	req.Name = strings.TrimSpace(req.Name)
	var volumeID string
	if req.Name == "" {
		generated := uuid.New().String()
		volumeID = generated
		req.Name = generated
	} else if len(req.Name) > models.MaxVolumeNameLen {
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, fmt.Sprintf(
			"volume name exceeds max length %d", models.MaxVolumeNameLen,
		))}
	} else if !isValidVolumeName(req.Name) {
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError,
			"volume name must match ^[a-zA-Z0-9_-]+$")}
	} else {
		volumeID = req.Name
	}

	if req.Driver == "" {
		p, ok := plugin.First()
		if !ok {
			return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterInternalError, "no volume plugin registered")}
		}
		req.Driver = p.Name()
	}

	p, ok := plugin.Get(req.Driver)
	if !ok {
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "unknown driver: "+req.Driver)}
	}

	// Reject duplicate names (= duplicate IDs) before hitting the plugin.
	var existing models.VolumeRecord
	err := dao.Default().WithContext(r.Context()).
		Where("volume_id = ? AND deleted_at IS NULL", volumeID).
		First(&existing).Error
	if err == nil {
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_Conflict, "volume already exists: "+volumeID)}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db error checking duplicate: "+err.Error())}
	}

	info, err := p.Create(r.Context(), volumeID, req.Name)
	if err != nil {
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterInternalError, "plugin create error: "+err.Error())}
	}

	record := &models.VolumeRecord{
		VolumeID: volumeID,
		Name:     req.Name,
		Driver:   req.Driver,
		Token:    info.Token,
	}
	if err := dao.Default().WithContext(r.Context()).Create(record).Error; err != nil {
		// Best-effort: try to destroy the volume we just created to avoid orphans.
		_ = p.Destroy(r.Context(), volumeID)
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db create error: "+err.Error())}
	}

	item := volumeItemFromRecord(record)
	rt.RetCode = 0
	return &singleVolumeRes{Ret: retOK(), Volume: &item}
}

// handleGetVolume implements GET /cube/volume/{id}
func handleGetVolume(_ http.ResponseWriter, r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	volumeID := extractVolumeID(r.URL.Path)
	if volumeID == "" {
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "volumeID is required")}
	}

	var record models.VolumeRecord
	err := dao.Default().
		WithContext(r.Context()).
		Where("volume_id = ? AND deleted_at IS NULL", volumeID).
		First(&record).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_NotFound, "volume not found: "+volumeID)}
		}
		return &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db error: "+err.Error())}
	}

	item := volumeItemFromRecord(&record)
	rt.RetCode = 0
	return &singleVolumeRes{Ret: retOK(), Volume: &item}
}

// handleDeleteVolume implements DELETE /cube/volume/{id}
func handleDeleteVolume(_ http.ResponseWriter, r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	volumeID := extractVolumeID(r.URL.Path)
	if volumeID == "" {
		return &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "volumeID is required")}
	}

	var record models.VolumeRecord
	err := dao.Default().
		WithContext(r.Context()).
		Where("volume_id = ? AND deleted_at IS NULL", volumeID).
		First(&record).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_NotFound, "volume not found: "+volumeID)}
		}
		return &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db error: "+err.Error())}
	}

	// Refuse to delete a volume that is still attached on one or more nodes.
	// RefCount is maintained from the node-level transitions Cubelet reports on
	// sandbox create/destroy; a non-zero value means live sandboxes still use it.
	if record.RefCount != 0 {
		return &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_Conflict, fmt.Sprintf(
			"volume %s is in use by %d node(s); destroy the sandboxes using it before deleting",
			volumeID, record.RefCount,
		))}
	}

	p, ok := plugin.Get(record.Driver)
	if !ok {
		return &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "unknown driver: "+record.Driver)}
	}

	if destroyErr := p.Destroy(r.Context(), volumeID); destroyErr != nil {
		return &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterInternalError, "plugin destroy error: "+destroyErr.Error())}
	}

	// Soft-delete: GORM's Delete respects the deleted_at column.
	if dbErr := dao.Default().WithContext(r.Context()).Delete(&record).Error; dbErr != nil {
		return &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db delete error: "+dbErr.Error())}
	}

	rt.RetCode = 0
	return &deleteVolumeRes{Ret: retOK(), VolumeID: volumeID}
}

// isValidVolumeName matches CubeAPI's NewVolume::name_is_valid:
// non-empty names must be ^[a-zA-Z0-9_-]+$ (length checked separately).
func isValidVolumeName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return name != ""
}
