// Package contenttype picks the MIME type stored for a file written by mount
// or filer.copy: the content decides, and the file name only when the content
// says nothing specific.
package contenttype

import (
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/gabriel-vasile/mimetype"
)

// sniffLen is how much of a file DetectReader looks at, as net/http does.
const sniffLen = 512

// overrides fix extensions whose system mapping is missing or wrong for
// streaming (HLS) content.
var overrides = map[string]string{
	".m3u8": "application/vnd.apple.mpegurl",
	".ts":   "video/mp2t",
}

// Detect sniffs data with the mimetype library, then net/http, and falls back
// to the extension when both only find generic text or binary.
func Detect(filename string, data []byte) string {
	libraryType := strings.TrimSpace(mimetype.Detect(data).String())
	if !IsWeak(libraryType) {
		return libraryType
	}

	stdlibType := strings.TrimSpace(http.DetectContentType(data))
	if !IsWeak(stdlibType) {
		return stdlibType
	}

	if extensionType := ByExtension(filename); extensionType != "" {
		return extensionType
	}
	if stdlibType != "" {
		return stdlibType
	}
	return libraryType
}

// DetectReader detects the type of the file name whose content r holds, and
// leaves r at its start. An empty file goes by its name. Content that is
// unknown binary gets "", so that whoever serves the file picks the type.
func DetectReader(name string, r io.ReadSeeker) (string, error) {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	head := make([]byte, sniffLen)
	n, err := io.ReadFull(r, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if n == 0 {
		return ByExtension(name), nil
	}
	detected := Detect(filepath.Base(name), head[:n])
	if detected == "application/octet-stream" {
		return "", nil
	}
	return detected, nil
}

func ByExtension(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if override := overrides[ext]; override != "" {
		return override
	}
	return mime.TypeByExtension(ext)
}

// IsWeak reports a type too generic to describe the file.
func IsWeak(value string) bool {
	if value == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(value)
	if err == nil {
		value = mediaType
	}
	value = strings.ToLower(strings.TrimSpace(value))
	return value == "application/octet-stream" || value == "text/plain"
}
