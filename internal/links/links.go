// Package links resolves configuration links: real symlinks and "link
// files" (a short file holding one relative path, which is what git writes
// for a symlink on Windows with core.symlinks=false). Targets must exist and
// stay inside the configuration root.
package links

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
)

// maxLinkFile is the largest file considered a link file.
const maxLinkFile = 1024

// Skipped reports whether a directory entry is disabled: hidden (".name")
// or renamed to "*.off".
func Skipped(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".off")
}

// Resolve returns the absolute target of path if it is a symlink or a link
// file pointing to an existing file or directory inside root. ok is false
// for anything else (scripts, empty files, text files, links leaving root).
func Resolve(root, path string) (target string, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", false
	}

	var dest string
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		dest, err = os.Readlink(path)
		if err != nil {
			return "", false
		}
	case fi.Mode().IsRegular() && fi.Size() > 0 && fi.Size() <= maxLinkFile && !hasContentExt(path):
		data, err := os.ReadFile(path)
		if err != nil {
			return "", false
		}
		line := string(bytes.TrimSpace(data))
		if line == "" || strings.ContainsAny(line, "\n\r\x00") {
			return "", false
		}
		dest = line
	default:
		return "", false
	}

	dest = filepath.FromSlash(strings.ReplaceAll(dest, `\`, "/"))
	if filepath.IsAbs(dest) || filepath.VolumeName(dest) != "" {
		return "", false // links must be relative to survive clones and mounts
	}
	target = filepath.Clean(filepath.Join(filepath.Dir(path), dest))
	if !Inside(root, target) {
		return "", false
	}
	return target, true
}

// Inside reports whether path exists and, with all symlinks resolved, lies
// within root.
func Inside(root, path string) bool {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(realRoot, realPath)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// hasContentExt reports files that are content, never link files.
func hasContentExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".lua", ".yaml", ".yml", ".json", ".md", ".txt", ".off":
		return true
	}
	return false
}
