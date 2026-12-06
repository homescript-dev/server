package events

import (
	"path/filepath"
	"testing"
)

func TestSafeDir(t *testing.T) {
	base := filepath.Join("cfg", "events", "device")
	if _, ok := safeDir(base, "lamp", "state"); !ok {
		t.Error("valid path rejected")
	}
	if _, ok := safeDir(base, "lamp", "../../../../tmp"); ok {
		t.Error("attribute path traversal accepted")
	}
}
