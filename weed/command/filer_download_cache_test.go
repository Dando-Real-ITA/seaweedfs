package command

import (
	"strings"
	"testing"

	flag "github.com/seaweedfs/seaweedfs/weed/util/fla9"
)

func TestWebDavCacheCompatibilityFlags(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		env         []string
		saved       map[string]string
		wantDir     string
		wantSize    int64
		wantEntries int64
	}{
		{name: "defaults", wantSize: defaultDownloadCacheCapacityMB, wantEntries: defaultChunkCacheMemoryEntries},
		{
			name:    "legacy flags",
			args:    []string{"-webdav.cacheDir=/legacy", "-webdav.cacheCapacityMB=64", "-webdav.cacheInMemoryEntries=12"},
			wantDir: "/legacy", wantSize: 64, wantEntries: 12,
		},
		{
			name: "filer values win even when zero",
			args: []string{"-webdav.cacheDir=/legacy", "-webdav.cacheCapacityMB=64", "-webdav.cacheInMemoryEntries=12",
				"-FILERcacheDir=", "-FILERcacheCapacityMB=0", "-FILERcacheInMemoryEntries=0"},
			wantSize: 0, wantEntries: 0,
		},
		{
			name: "independent precedence",
			args: []string{"-FILERcacheCapacityMB=8192", "-webdav.cacheCapacityMB=64", "-webdav.cacheDir=/legacy",
				"-webdav.cacheInMemoryEntries=0"},
			wantDir: "/legacy", wantSize: 8192, wantEntries: 0,
		},
		{
			name:    "environment flags",
			env:     []string{"CACHE_ALIAS_TEST_WEBDAV_CACHEDIR=/env", "CACHE_ALIAS_TEST_WEBDAV_CACHECAPACITYMB=64", "CACHE_ALIAS_TEST_FILER_CACHECAPACITYMB=0"},
			wantDir: "/env", wantSize: 0, wantEntries: defaultChunkCacheMemoryEntries,
		},
		{
			name:    "saved legacy values",
			saved:   map[string]string{"webdav.cacheDir": "/saved", "webdav.cacheCapacityMB": "0", "webdav.cacheInMemoryEntries": "11"},
			wantDir: "/saved", wantSize: 0, wantEntries: 11,
		},
		{
			name:    "saved filer values override legacy flags",
			args:    []string{"-webdav.cacheDir=/legacy", "-webdav.cacheCapacityMB=64"},
			saved:   map[string]string{"FILERcacheDir": "/saved", "FILERcacheCapacityMB": "0"},
			wantDir: "/saved", wantSize: 0, wantEntries: defaultChunkCacheMemoryEntries,
		},
	}
	for _, prefix := range []string{"", "filer."} {
		for _, tc := range tests {
			t.Run(prefix+tc.name, func(t *testing.T) {
				fs := flag.NewFlagSetWithEnvPrefix("test", "CACHE_ALIAS_TEST", flag.ContinueOnError)
				var options filerDownloadCacheOptions
				options.registerFlags(fs, prefix)
				options.registerWebDavCompatibilityFlags(fs, prefix)
				var args []string
				for _, arg := range tc.args {
					args = append(args, strings.ReplaceAll(arg, "FILER", prefix))
				}
				if err := fs.Parse(args); err != nil {
					t.Fatal(err)
				}
				var env []string
				for _, item := range tc.env {
					env = append(env, strings.ReplaceAll(item, "FILER_", strings.ToUpper(strings.ReplaceAll(prefix, ".", "_"))))
				}
				if err := fs.ParseEnv(env); err != nil {
					t.Fatal(err)
				}
				saved := make(map[string]string)
				for name, value := range tc.saved {
					name = strings.ReplaceAll(name, "FILER", prefix)
					if err := fs.Lookup(name).Value.Set(value); err != nil {
						t.Fatal(err)
					}
					saved[name] = value
				}
				options.applyWebDavCompatibilityFlags(fs, prefix, saved)
				got := options.serverOption()
				if got.DownloadCacheDir != tc.wantDir || got.DownloadCacheCapacityMB != tc.wantSize || got.DownloadCacheMemoryEntries != tc.wantEntries {
					t.Fatalf("cache options = (%q, %d, %d), want (%q, %d, %d)", got.DownloadCacheDir, got.DownloadCacheCapacityMB,
						got.DownloadCacheMemoryEntries, tc.wantDir, tc.wantSize, tc.wantEntries)
				}
			})
		}
	}
}
