package treewalk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"sort"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var ErrIncompleteRecoveryHistory = errors.New("recovery history is incomplete")

type RecoveryHistoryEvent struct {
	DeliveryTsNs int64
	MutationTsNs int64
	SourcePath   string
	TargetPath   string
	Event        *filer_pb.SubscribeMetadataResponse
}

type RecoveryHistoryResult struct {
	RequestedSinceNs        int64
	RequestedUntilNs        int64
	CoverageStartNs         int64
	DeliveryCursorThroughNs int64
	Events                  []RecoveryHistoryEvent
}

// ReadRecoveryHistory reads a bounded mutation-time range. The filer supplies
// the conservative start of its local retention coverage; older ranges fail
// closed rather than assuming that retained payloads are available.
//
// A rename over an existing file logs the replaced file's delete just before
// the rename, but stamps it after the rename's commit. The two are one
// mutation, so the range keeps or drops them together, by the rename's stamp.
func ReadRecoveryHistory(ctx context.Context, client filer_pb.FilerClient, clientName, pathPrefix string, sinceNs, untilNs int64, maxEvents int) (*RecoveryHistoryResult, error) {
	if pathPrefix == "" || pathPrefix[0] != '/' {
		return nil, fmt.Errorf("recovery history path %q must be absolute", pathPrefix)
	}
	if path.Clean(pathPrefix) != pathPrefix {
		return nil, fmt.Errorf("recovery history path %q must be clean", pathPrefix)
	}
	if sinceNs <= 0 || untilNs <= sinceNs || untilNs > time.Now().UnixNano() {
		return nil, fmt.Errorf("recovery history requires a positive since time and an until time between since and now")
	}
	if maxEvents <= 0 {
		return nil, fmt.Errorf("recovery history event limit must be positive")
	}
	activeSinceNs, retention, err := recoveryHistoryStart(ctx, client)
	if err != nil {
		return nil, err
	}
	logTTLSeconds, err := recoveryLogTTLSeconds(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("%w: read metadata log TTL: %w", ErrIncompleteRecoveryHistory, err)
	}
	if logTTLSeconds > 0 && time.Duration(logTTLSeconds)*time.Second < retention {
		return nil, fmt.Errorf("%w: metadata log TTL %s is shorter than deletion retention %s",
			ErrIncompleteRecoveryHistory, time.Duration(logTTLSeconds)*time.Second, retention)
	}
	logStartNs, err := recoveryLogStart(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("find recovery log start: %w", err)
	}
	if logStartNs <= 0 {
		return nil, fmt.Errorf("%w: no persisted metadata logs are available", ErrIncompleteRecoveryHistory)
	}
	coverageStartNs := max(activeSinceNs, logStartNs, time.Now().Add(-retention).UnixNano())
	if sinceNs < coverageStartNs {
		return nil, fmt.Errorf("%w: requested since %d is before available coverage start %d",
			ErrIncompleteRecoveryHistory, sinceNs, coverageStartNs)
	}

	deliveryThroughNs, err := recoverySnapshot(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("read recovery coverage watermark: %w", err)
	}
	if deliveryThroughNs < untilNs {
		return nil, fmt.Errorf("%w: filer log watermark %d is before requested upper bound %d",
			ErrIncompleteRecoveryHistory, deliveryThroughNs, untilNs)
	}

	result := &RecoveryHistoryResult{
		RequestedSinceNs:        sinceNs,
		RequestedUntilNs:        untilNs,
		CoverageStartNs:         coverageStartNs,
		DeliveryCursorThroughNs: deliveryThroughNs,
	}
	scanned := 0
	// Deletes that a later rename onto the same path may have replaced: those
	// in range by their index, those stamped past untilNs held back.
	replacedInRange := make(map[string]int)
	replacedAfterRange := make(map[string]RecoveryHistoryEvent)
	dropped := make(map[int]bool)
	err = client.WithFilerClient(true, func(c filer_pb.SeaweedFilerClient) error {
		stream, err := c.SubscribeMetadata(ctx, &filer_pb.SubscribeMetadataRequest{
			ClientName:             clientName,
			PathPrefix:             pathPrefix,
			SinceNs:                coverageStartNs - 1,
			UntilNs:                deliveryThroughNs,
			ClientId:               util.RandomInt32(),
			ClientSupportsBatching: true,
			RequireCompleteHistory: true,
		})
		if err != nil {
			return fmt.Errorf("subscribe to metadata history: %w", err)
		}
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				if err := ctx.Err(); err != nil {
					return err
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("read metadata history: %w", err)
			}
			for _, event := range append([]*filer_pb.SubscribeMetadataResponse{resp}, resp.Events...) {
				if event == nil || event.EventNotification == nil || filer_pb.IsEmpty(event) ||
					!filer_pb.MetadataEventMatchesSubscription(event, pathPrefix, nil, nil) {
					continue
				}
				scanned++
				if scanned > maxEvents {
					return fmt.Errorf("%w: scan exceeded the event limit of %d",
						ErrIncompleteRecoveryHistory, maxEvents)
				}
				mutationTsNs := event.MutationTsNs
				if mutationTsNs == 0 {
					mutationTsNs = event.TsNs
				}
				item := RecoveryHistoryEvent{
					DeliveryTsNs: event.TsNs,
					MutationTsNs: mutationTsNs,
					SourcePath:   filer_pb.MetadataEventSourceFullPath(event),
					TargetPath:   filer_pb.MetadataEventTargetFullPath(event),
					Event:        event,
				}
				oldEntry, newEntry := event.EventNotification.OldEntry, event.EventNotification.NewEntry
				isDelete := oldEntry != nil && newEntry == nil
				if oldEntry != nil && newEntry != nil && item.SourcePath != item.TargetPath {
					if index, found := replacedInRange[item.TargetPath]; found &&
						result.Events[index].MutationTsNs > mutationTsNs && mutationTsNs <= sinceNs {
						dropped[index] = true
					}
					if replaced, found := replacedAfterRange[item.TargetPath]; found &&
						replaced.MutationTsNs > mutationTsNs && mutationTsNs > sinceNs && mutationTsNs <= untilNs {
						result.Events = append(result.Events, replaced)
					}
				}
				for _, touched := range []string{item.SourcePath, item.TargetPath} {
					delete(replacedInRange, touched)
					delete(replacedAfterRange, touched)
				}
				if mutationTsNs <= sinceNs {
					continue
				}
				if mutationTsNs > untilNs {
					if isDelete {
						replacedAfterRange[item.SourcePath] = item
					}
					continue
				}
				if isDelete {
					replacedInRange[item.SourcePath] = len(result.Events)
				}
				result.Events = append(result.Events, item)
			}
		}
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			status.Code(err) == codes.DataLoss || status.Code(err) == codes.Unavailable {
			return nil, fmt.Errorf("%w: read metadata history: %w", ErrIncompleteRecoveryHistory, err)
		}
		return nil, err
	}
	if len(dropped) > 0 {
		kept := result.Events[:0]
		for index, event := range result.Events {
			if !dropped[index] {
				kept = append(kept, event)
			}
		}
		result.Events = kept
	}
	sort.SliceStable(result.Events, func(i, j int) bool {
		if result.Events[i].MutationTsNs != result.Events[j].MutationTsNs {
			return result.Events[i].MutationTsNs < result.Events[j].MutationTsNs
		}
		return result.Events[i].DeliveryTsNs < result.Events[j].DeliveryTsNs
	})
	return result, nil
}

func recoveryHistoryStart(ctx context.Context, client filer_pb.FilerClient) (int64, time.Duration, error) {
	var config *filer_pb.GetFilerConfigurationResponse
	err := client.WithFilerClient(false, func(c filer_pb.SeaweedFilerClient) error {
		var err error
		config, err = c.GetFilerConfiguration(ctx, &filer_pb.GetFilerConfigurationRequest{})
		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("read metadata history capability: %w", err)
	}
	if config == nil {
		return 0, 0, fmt.Errorf("%w: filer returned no configuration", ErrIncompleteRecoveryHistory)
	}
	for _, capability := range config.GetCapabilities() {
		if capability == filer_pb.CapabilityStrictMetadataHistoryGaps {
			if config.GetDeletionRetentionNs() <= 0 {
				return 0, 0, fmt.Errorf("%w: master deletion retention is disabled", ErrIncompleteRecoveryHistory)
			}
			if config.GetRecoveryHistoryStartNs() <= 0 {
				return 0, 0, fmt.Errorf("%w: retention coverage start is unavailable", ErrIncompleteRecoveryHistory)
			}
			return config.GetRecoveryHistoryStartNs(), time.Duration(config.GetDeletionRetentionNs()), nil
		}
	}
	return 0, 0, fmt.Errorf("%w: filer does not advertise strict metadata-gap handling", ErrIncompleteRecoveryHistory)
}

func recoveryLogStart(ctx context.Context, client filer_pb.FilerClient) (int64, error) {
	var start int64
	err := client.WithFilerClient(false, func(c filer_pb.SeaweedFilerClient) error {
		var err error
		start, err = LogStartTsNs(ctx, c)
		return err
	})
	return start, err
}

// recoveryLogTTLSeconds reads the latest metadata-log minute and returns its
// shortest positive entry TTL. A shorter TTL than the configured deletion
// retention cannot prove complete history for the retention window.
func recoveryLogTTLSeconds(ctx context.Context, client filer_pb.FilerClient) (int32, error) {
	var ttlSeconds int32
	err := client.WithFilerClient(false, func(c filer_pb.SeaweedFilerClient) error {
		days, err := names(ctx, c, filer.SystemLogDir, func(name string) bool {
			_, err := time.Parse("2006-01-02", name)
			return err == nil
		})
		if err != nil {
			return err
		}
		sort.Sort(sort.Reverse(sort.StringSlice(days)))
		for _, day := range days {
			dir := filer.SystemLogDir + "/" + day
			minutes, err := names(ctx, c, dir, func(name string) bool {
				if len(name) < 5 {
					return false
				}
				_, err := time.Parse("15-04", name[:5])
				return err == nil
			})
			if err != nil {
				return err
			}
			sort.Sort(sort.Reverse(sort.StringSlice(minutes)))
			for _, minute := range minutes {
				var latestTTL int32
				err := filer_pb.SeaweedList(ctx, c, dir, "", func(entry *filer_pb.Entry, _ bool) error {
					if len(entry.GetName()) >= 5 && entry.GetName()[:5] == minute[:5] {
						if ttl := entry.GetAttributes().GetTtlSec(); ttl > 0 && (latestTTL == 0 || ttl < latestTTL) {
							latestTTL = ttl
						}
					}
					return nil
				}, "", false, math.MaxInt32)
				if err != nil {
					return err
				}
				ttlSeconds = latestTTL
				return nil
			}
		}
		return nil
	})
	return ttlSeconds, err
}

func recoverySnapshot(ctx context.Context, client filer_pb.FilerClient) (int64, error) {
	var snapshot int64
	err := client.WithFilerClient(false, func(c filer_pb.SeaweedFilerClient) error {
		var err error
		snapshot, err = filer_pb.DoSeaweedListWithSnapshot(ctx, c, util.FullPath("/"), "", func(*filer_pb.Entry, bool) error {
			return nil
		}, "", false, 1, 0)
		return err
	})
	return snapshot, err
}
