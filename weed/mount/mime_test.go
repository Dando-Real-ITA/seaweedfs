package mount

import "testing"

func TestSelectMimeTypeOnFlush_UsesHLSOverridesForWeakDetectedTypes(t *testing.T) {
	testCases := []struct {
		name     string
		fileName string
		detected string
		existing string
		want     string
	}{
		{
			name:     "playlist from text sniff",
			fileName: "index.m3u8",
			detected: "text/plain; charset=utf-8",
			want:     "application/vnd.apple.mpegurl",
		},
		{
			name:     "segment from octet sniff",
			fileName: "segment.ts",
			detected: "application/octet-stream",
			want:     "video/mp2t",
		},
		{
			name:     "empty new playlist",
			fileName: "index.m3u8",
			want:     "application/vnd.apple.mpegurl",
		},
		{
			name:     "replace weak existing mime on close",
			fileName: "segment.ts",
			existing: "text/plain; charset=utf-8",
			want:     "video/mp2t",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := selectMimeTypeOnFlush(testCase.fileName, testCase.detected, testCase.existing); got != testCase.want {
				t.Fatalf("selectMimeTypeOnFlush(%q, %q, %q) = %q, want %q", testCase.fileName, testCase.detected, testCase.existing, got, testCase.want)
			}
		})
	}
}

func TestSelectMimeTypeOnFlush_KeepsStrongDetectedOrExistingMime(t *testing.T) {
	testCases := []struct {
		name     string
		fileName string
		detected string
		existing string
		want     string
	}{
		{
			name:     "keep strong detected mime",
			fileName: "image.ts",
			detected: "image/png",
			want:     "image/png",
		},
		{
			name:     "preserve existing mime when no new detection",
			fileName: "notes.txt",
			existing: "text/markdown",
			want:     "text/markdown",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := selectMimeTypeOnFlush(testCase.fileName, testCase.detected, testCase.existing); got != testCase.want {
				t.Fatalf("selectMimeTypeOnFlush(%q, %q, %q) = %q, want %q", testCase.fileName, testCase.detected, testCase.existing, got, testCase.want)
			}
		})
	}
}
