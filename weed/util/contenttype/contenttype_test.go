package contenttype

import (
	"mime"
	"testing"
)

func TestDetectPrefersContentThenExtension(t *testing.T) {
	testCases := []struct {
		name     string
		fileName string
		data     []byte
		want     string
	}{
		{
			name:     "playlist detected by library",
			fileName: "index.m3u8",
			data:     []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:10,\nsegment0.ts\n"),
			want:     "application/vnd.apple.mpegurl",
		},
		{
			name:     "plain text keeps detector result",
			fileName: "notes.txt",
			data:     []byte("hello world\n"),
			want:     "text/plain; charset=utf-8",
		},
		{
			name:     "empty playlist falls back to extension",
			fileName: "index.m3u8",
			want:     "application/vnd.apple.mpegurl",
		},
		{
			name:     "empty segment falls back to extension override",
			fileName: "segment.ts",
			want:     "video/mp2t",
		},
		{
			name:     "javascript sniffed as plain text falls back to extension",
			fileName: "app.js",
			data:     []byte("console.log('hello')\n"),
			want:     mime.TypeByExtension(".js"),
		},
		{
			name:     "content wins over a mismatching extension",
			fileName: "picture.txt",
			data:     []byte("\x89PNG\r\n\x1a\n"),
			want:     "image/png",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := Detect(testCase.fileName, testCase.data); got != testCase.want {
				t.Fatalf("Detect(%q, %q) = %q, want %q", testCase.fileName, string(testCase.data), got, testCase.want)
			}
		})
	}
}
