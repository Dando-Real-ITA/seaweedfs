package command

import (
	"os"
	"strings"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/storage"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

func init() {
	cmdCompact.Run = runCompact // break init cycle
}

var cmdCompact = &Command{
	UsageLine: "compact -dir=/tmp -volumeId=234",
	Short:     "run weed tool compact on volume file",
	Long: `Force an compaction to remove deleted files from volume files.
  The compacted .dat file is stored as .cpd file.
  The compacted .idx file is stored as .cpx file.

  This offline command cannot query the master's deletion retention window.
  By default it removes deleted data. For v3 volumes, use -method=index and set
  -deletionRetention to at least the master's configured retention to preserve
  deleted needles in the compacted output. This setting is an operator assertion,
  not a master configuration lookup. Retention-aware compaction refuses volumes
  whose format cannot preserve deleted needles.

  Supports two compaction methods:
    * data:  compacts based on the .dat file, works if .idx file is corrupted.
    * index: compacts based on the .idx file, works if deletion happened but not written to .dat files.

  `,
}

var (
	compactVolumePath        = cmdCompact.Flag.String("dir", ".", "data directory to store files")
	compactVolumeCollection  = cmdCompact.Flag.String("collection", "", "volume collection name")
	compactVolumeId          = cmdCompact.Flag.Int("volumeId", -1, "a volume id. The volume should already exist in the dir.")
	compactMethod            = cmdCompact.Flag.String("method", "data", "option to choose which compact method (data/index)")
	compactVolumePreallocate = cmdCompact.Flag.Int64("preallocateMB", 0, "preallocate volume disk space")
	compactDeletionRetention = cmdCompact.Flag.Duration("deletionRetention", 0, "preserve recent deleted needles for this duration; requires -method=index and must be at least the master's configured retention")
)

func runCompact(cmd *Command, args []string) bool {

	if *compactVolumeId == -1 {
		return false
	}
	if *compactDeletionRetention < 0 {
		glog.Errorf("-deletionRetention must not be negative")
		SetCommandExitStatus(1)
		return true
	}
	method := strings.ToLower(*compactMethod)
	if *compactDeletionRetention > 0 && method != "index" {
		glog.Errorf("-deletionRetention requires -method=index; data compaction cannot preserve deleted needles")
		SetCommandExitStatus(1)
		return true
	}

	*compactVolumePath = util.ResolvePath(*compactVolumePath)
	preallocateBytes := *compactVolumePreallocate * (1 << 20)

	vid := needle.VolumeId(*compactVolumeId)
	// NewVolume creates a missing .dat
	datFile := storage.VolumeFileName(*compactVolumePath, *compactVolumeCollection, int(vid)) + ".dat"
	if !util.FileExists(datFile) {
		glog.Errorf("Load Volume [ERROR] volume data file %s does not exist", datFile)
		SetCommandExitStatus(1)
		return true
	}
	v, err := storage.NewVolume(*compactVolumePath, *compactVolumePath, *compactVolumeCollection, vid, storage.NeedleMapInMemory, nil, nil, preallocateBytes, needle.GetCurrentVersion(), 0, 0)
	if err != nil {
		glog.Fatalf("Load Volume [ERROR] %s\n", err)
	}
	defer v.Close()

	opts := &storage.CompactOptions{
		PreallocateBytes:  preallocateBytes,
		MaxBytesPerSecond: 0, // unlimited
	}
	if *compactDeletionRetention > 0 {
		if unsupported := v.DeletionRetentionUnsupported(); unsupported != "" {
			glog.Errorf("cannot preserve deleted needles in volume %d: %s", v.Id, unsupported)
			SetCommandExitStatus(1)
			return true
		}
		opts.RetainDeletedSince = time.Now().Add(-*compactDeletionRetention)
	}
	switch method {
	case "data":
		err = v.CompactByVolumeData(opts)
	case "index":
		err = v.CompactByIndex(opts)
	default:
		glog.Errorf("unsupported compaction method %q", *compactMethod)
		SetCommandExitStatus(1)
		return true
	}
	if err != nil {
		for _, ext := range []string{".cpd", ".cpx"} {
			if rmErr := os.Remove(v.FileName(ext)); rmErr != nil && !os.IsNotExist(rmErr) {
				glog.Errorf("remove %s: %v", v.FileName(ext), rmErr)
			}
		}
		glog.Errorf("Compact Volume [ERROR] %s", err)
		SetCommandExitStatus(1)
	}

	return true
}
