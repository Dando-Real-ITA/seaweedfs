package mount

import "github.com/seaweedfs/seaweedfs/weed/util/contenttype"

func selectMimeTypeOnFlush(filename, detected, existing string) string {
	if extensionType := contenttype.ByExtension(filename); extensionType != "" {
		if contenttype.IsWeak(detected) {
			if detected == "" && existing != "" && !contenttype.IsWeak(existing) {
				return existing
			}
			return extensionType
		}
		if detected == "" && contenttype.IsWeak(existing) {
			return extensionType
		}
	}

	if detected != "" {
		return detected
	}
	if existing != "" {
		return existing
	}
	return contenttype.ByExtension(filename)
}
