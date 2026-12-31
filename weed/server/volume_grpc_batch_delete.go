package weed_server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/pb/volume_server_pb"
	"github.com/seaweedfs/seaweedfs/weed/storage"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"github.com/seaweedfs/seaweedfs/weed/topology"
	"google.golang.org/grpc/metadata"
)

const (
	volumeManifestDeleteStackKey = "weed-volume-manifest-delete-stack"
	maxVolumeManifestDeleteDepth = 32
)

func (vs *VolumeServer) BatchDelete(ctx context.Context, req *volume_server_pb.BatchDeleteRequest) (*volume_server_pb.BatchDeleteResponse, error) {
	resp := &volume_server_pb.BatchDeleteResponse{}

	if err := vs.checkGrpcAdminAuth(ctx); err != nil {
		return resp, err
	}

	if err := vs.CheckMaintenanceMode(); err != nil {
		return resp, err
	}

	now := uint64(time.Now().Unix())
	replicaErrs := make(map[needle.VolumeId]error)

	for _, fid := range req.FileIds {
		vid, id_cookie, err := operation.ParseFileId(fid)
		if err != nil {
			resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
				FileId: fid,
				Status: http.StatusBadRequest,
				Error:  err.Error()})
			continue
		}

		n := new(needle.Needle)
		volumeId, err := needle.NewVolumeId(vid)
		if err != nil {
			resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
				FileId: fid,
				Status: http.StatusBadRequest,
				Error:  err.Error()})
			continue
		}
		var fidCookie types.Cookie
		var parsedNeedleID types.NeedleId
		if req.SkipCookieCheck {
			n.Id, fidCookie, err = needle.ParseNeedleIdCookie(id_cookie)
			if err != nil {
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusBadRequest,
					Error:  err.Error()})
				continue
			}
			parsedNeedleID = n.Id
		} else {
			if err := n.ParsePath(id_cookie); err != nil {
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusBadRequest,
					Error:  err.Error()})
				continue
			}
		}

		if !req.SkipReplicaCheck {
			if err := vs.checkDeleteReplicas(volumeId, replicaErrs); err != nil {
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusServiceUnavailable,
					Error:  err.Error(),
				})
				continue
			}
			parsedNeedleID = n.Id
		}
		ecVolume, isEcVolume := vs.store.FindEcVolume(volumeId)
		var manifest *operation.ChunkManifest
		if isEcVolume {
			if !req.SkipCookieCheck {
				cookie := n.Cookie
				if _, err := vs.store.ReadEcShardNeedle(volumeId, n, nil); err != nil {
					resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
						FileId: fid,
						Status: http.StatusNotFound,
						Error:  err.Error(),
					})
					continue
				}
				if n.Cookie != cookie {
					resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
						FileId: fid,
						Status: http.StatusBadRequest,
						Error:  "File Random Cookie does not match.",
					})
					continue
				}
				// Only this read has the payload: without a cookie check the
				// EC delete reads the needle itself, as before, and does not
				// look for a manifest.
				if n.IsChunkedManifest() {
					if manifest, err = vs.deleteNeedleManifestChildren(ctx, fid, n, req.Fsync); err != nil {
						resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
							FileId: fid,
							Status: http.StatusInternalServerError,
							Error:  err.Error(),
						})
						continue
					}
				}
			}
		} else {
			requestedId, requestedCookie := n.Id, n.Cookie
			_, readErr := vs.store.ReadVolumeNeedle(volumeId, n, deleteReadOption(), nil)
			if v := vs.store.GetVolume(volumeId); !req.SkipCookieCheck && v != nil && (readErr != nil || n.Cookie != requestedCookie) {
				// a refused delete must not cancel a write that can still land
				if refused := v.CheckDeletable(); refused != nil {
					resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
						FileId: fid,
						Status: http.StatusInternalServerError,
						Error:  refused.Error(),
					})
					continue
				}
				// the write this delete undoes can still be queued here
				v.CancelPendingWrites(requestedId, requestedCookie)
				n.Id = requestedId // a failed read can have found another needle
				_, readErr = vs.store.ReadVolumeNeedle(volumeId, n, deleteReadOption(), nil)
			}
			if readErr != nil {
				if !req.SkipCookieCheck || (!errors.Is(readErr, storage.ErrorNotFound) && !errors.Is(readErr, storage.ErrorDeleted)) {
					resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
						FileId: fid,
						Status: http.StatusNotFound,
						Error:  readErr.Error(),
					})
					continue
				}
				n = &needle.Needle{Id: parsedNeedleID, Cookie: fidCookie}
			} else {
				if !req.SkipCookieCheck && n.Cookie != requestedCookie {
					resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
						FileId: fid,
						Status: http.StatusBadRequest,
						Error:  "File Random Cookie does not match.",
					})
					continue
				}
				if req.SkipCookieCheck {
					n.Cookie = fidCookie
				}
				if n.IsChunkedManifest() {
					if manifest, err = vs.deleteNeedleManifestChildren(ctx, fid, n, req.Fsync); err != nil {
						resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
							FileId: fid,
							Status: http.StatusInternalServerError,
							Error:  err.Error(),
						})
						continue
					}
				}
			}
		}

		if isEcVolume {
			n.Cookie = fidCookie
		}

		n.LastModified = now
		deleteSize := int64(n.Size)
		if manifest != nil {
			deleteSize = manifest.Size
		}
		if !isEcVolume {
			if size, err := vs.store.DeleteVolumeNeedle(volumeId, n, req.Fsync); err != nil {
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusInternalServerError,
					Error:  err.Error()},
				)
			} else if size == 0 {
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusNotModified},
				)
			} else {
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusAccepted,
					Size:   uint32(deleteSize)},
				)
			}
		} else {
			// the cookie, unless skipped, was checked above
			size, err := vs.store.DeleteEcShardNeedle(ecVolume, n, nil)
			if errors.Is(err, storage.ErrorDeleted) {
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusNotModified},
				)
			} else if err != nil {
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusInternalServerError,
					Error:  err.Error()},
				)
			} else {
				if manifest != nil {
					size = manifest.Size
				}
				resp.Results = append(resp.Results, &volume_server_pb.DeleteResult{
					FileId: fid,
					Status: http.StatusAccepted,
					Size:   uint32(size)},
				)
			}
		}
	}

	return resp, nil

}

// deleteNeedleManifestChildren loads the chunk manifest n holds and deletes
// its children, so the manifest is tombstoned only once they are gone.
func (vs *VolumeServer) deleteNeedleManifestChildren(ctx context.Context, fileID string, n *needle.Needle, fsync bool) (*operation.ChunkManifest, error) {
	manifest, err := operation.LoadChunkManifest(n.Data, n.IsCompressed())
	if err != nil {
		return nil, err
	}
	return manifest, vs.deleteChunkManifestChildren(ctx, fileID, manifest, fsync)
}

func (vs *VolumeServer) deleteChunkManifestChildren(ctx context.Context, fileID string, manifest *operation.ChunkManifest, fsync bool) error {
	incoming, _ := metadata.FromIncomingContext(ctx)
	stack := incoming.Get(volumeManifestDeleteStackKey)
	if len(stack) >= maxVolumeManifestDeleteDepth {
		return errors.New("chunk manifest nesting exceeds the batch-delete limit")
	}
	for _, ancestor := range stack {
		if ancestor == fileID {
			return errors.New("chunk manifest cycle detected during batch delete")
		}
	}

	childIDs := make([]string, 0, len(manifest.Chunks))
	for _, child := range manifest.Chunks {
		if child == nil || child.Fid == "" {
			return errors.New("chunk manifest contains a child without a file ID")
		}
		childIDs = append(childIDs, child.Fid)
	}
	if len(childIDs) == 0 {
		return nil
	}

	// The handler's context carries the caller's stack as incoming metadata
	// only; forward all of it, or a cycle longer than one manifest is never
	// seen and the depth limit never reached.
	forwarded := make([]string, 0, 2*(len(stack)+1))
	for _, ancestor := range stack {
		forwarded = append(forwarded, volumeManifestDeleteStackKey, ancestor)
	}
	forwarded = append(forwarded, volumeManifestDeleteStackKey, fileID)
	deleteCtx := metadata.AppendToOutgoingContext(ctx, forwarded...)
	lookup := func(volumeIDs []string) (map[string]*operation.LookupResult, error) {
		return operation.LookupVolumeIdsWithContext(deleteCtx, vs.GetMaster, vs.grpcDialOption, volumeIDs)
	}
	results := operation.DeleteFileIdsWithLookupVolumeId(deleteCtx, vs.grpcDialOption, childIDs, fsync, lookup)
	resultsByID := make(map[string][]*volume_server_pb.DeleteResult, len(childIDs))
	for _, result := range results {
		resultsByID[result.FileId] = append(resultsByID[result.FileId], result)
	}
	for _, childID := range childIDs {
		childResults := resultsByID[childID]
		if len(childResults) == 0 {
			return fmt.Errorf("delete chunk-manifest child %s: no result from volume servers", childID)
		}
		for _, result := range childResults {
			if result.Error == "" || strings.Contains(result.Error, storage.ErrorDeleted.Error()) ||
				result.Error == storage.ErrorNotFound.Error() {
				continue
			}
			return fmt.Errorf("delete chunk-manifest child %s: %s", childID, result.Error)
		}
	}
	return nil
}

// checkDeleteReplicas refuses a delete the master cannot route to every
// replica, as the HTTP delete path does, so an offline replica does not keep
// the needle once it returns.
func (vs *VolumeServer) checkDeleteReplicas(volumeId needle.VolumeId, checked map[needle.VolumeId]error) error {
	if err, found := checked[volumeId]; found {
		return err
	}
	var err error
	if v := vs.store.GetVolume(volumeId); v != nil && v.ReplicaPlacement.GetCopyCount() > 1 {
		_, err = topology.GetRemoteReplications(vs.store, vs.grpcDialOption, volumeId, vs.GetMaster)
	}
	checked[volumeId] = err
	return err
}
