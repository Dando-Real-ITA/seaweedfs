package command

import (
	"testing"

	"github.com/seaweedfs/seaweedfs/weed/pb"
)

func TestS3DownloadCacheIdentity(t *testing.T) {
	filers := []pb.ServerAddress{"filer-b:8888", "filer-a:8888"}
	masters := []pb.ServerAddress{"master-b:9333", "master-a:9333"}
	identity := s3DownloadCacheIdentity("127.0.0.1", 8333, filers, masters)
	reordered := s3DownloadCacheIdentity("127.0.0.1", 8333,
		[]pb.ServerAddress{"filer-a:8888", "filer-b:8888"}, []pb.ServerAddress{"master-a:9333", "master-b:9333"})
	if identity != reordered {
		t.Fatal("address order changed cache identity")
	}
	if filers[0] != "filer-b:8888" || masters[0] != "master-b:9333" {
		t.Fatal("identity calculation changed the configured address order")
	}
	if identity == s3DownloadCacheIdentity("127.0.0.1", 8333, []pb.ServerAddress{"other:8888"}, masters) {
		t.Fatal("different filer configuration reused cache identity")
	}
	if identity == s3DownloadCacheIdentity("127.0.0.1", 8334, filers, masters) {
		t.Fatal("different S3 ports reused cache identity")
	}
}
