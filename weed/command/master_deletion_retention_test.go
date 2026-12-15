package command

import (
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/util"
)

func TestMasterDeletionRetentionDoesNotReadMasterConfig(t *testing.T) {
	const key = "master.deletion_retention"
	v := util.GetViper()
	previous := v.Get(key)
	v.Set(key, "36h")
	t.Cleanup(func() { v.Set(key, previous) })

	for _, tt := range []struct {
		name string
		args []string
		want time.Duration
	}{
		{name: "toml only"},
		{name: "startup flag", args: []string{"-master.deletionRetention=72h"}, want: 72 * time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &Command{}
			retention := cmd.Flag.Duration("master.deletionRetention", 0, "")
			if err := cmd.Flag.Parse(tt.args); err != nil {
				t.Fatal(err)
			}
			options := &MasterOptions{deletionRetention: retention}
			if err := options.validateDeletionRetention("master.deletionRetention"); err != nil {
				t.Fatal(err)
			}
			if *retention != tt.want {
				t.Fatalf("deletion retention = %s, want %s", *retention, tt.want)
			}
		})
	}
}

func TestMasterDeletionRetentionRejectsNegativeFlag(t *testing.T) {
	cmd := &Command{}
	retention := cmd.Flag.Duration("master.deletionRetention", 0, "")
	if err := cmd.Flag.Parse([]string{"-master.deletionRetention=-1h"}); err != nil {
		t.Fatal(err)
	}
	options := &MasterOptions{deletionRetention: retention}
	if err := options.validateDeletionRetention("master.deletionRetention"); err == nil {
		t.Fatal("negative deletion retention was accepted")
	}
}
