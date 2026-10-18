package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// relPath returns p relative to root, or false if p is not inside root. Both
// are slash paths, as Immich stores them.
func relPath(root, p string) (string, bool) {
	rel, ok := strings.CutPrefix(path.Clean(p), root+"/")
	if !ok || rel == "" {
		return "", false
	}
	return rel, true
}

func isInside(root, p string) bool {
	_, ok := relPath(root, p)
	return ok
}

// lockedRel maps a library-relative path to its place in the locked folder:
// Oleg/pixel/x.jpg becomes Oleg/Locked/pixel/x.jpg. ok is false for a file
// already there, and for one not inside a user's folder, which has no
// locked folder to go to.
func lockedRel(rel, lockedDir string) (string, bool) {
	user, rest, found := strings.Cut(rel, "/")
	if !found || user == "" || rest == "" {
		return "", false
	}
	if inLocked(rel, lockedDir) {
		return "", false
	}
	return user + "/" + lockedDir + "/" + rest, true
}

// inLocked reports whether rel is inside a user's locked folder.
func inLocked(rel, lockedDir string) bool {
	_, rest, _ := strings.Cut(rel, "/")
	return strings.HasPrefix(rest, lockedDir+"/")
}

// freeTarget returns target, or, if a file is already there, the same name
// with "-<asset ID prefix>" before the extension. It never picks a name that
// is taken.
func freeTarget(target, assetID string) (string, error) {
	taken, err := exists(target)
	if err != nil || !taken {
		return target, err
	}
	ext := path.Ext(target)
	alt := strings.TrimSuffix(target, ext) + "-" + idPrefix(assetID) + ext
	taken, err = exists(alt)
	if err != nil {
		return "", err
	}
	if taken {
		return "", fmt.Errorf("both %s and %s already exist", target, alt)
	}
	return alt, nil
}

func idPrefix(id string) string {
	return id[:min(8, len(id))]
}

// moveFile renames src to dst, creating dst's directory. It refuses to
// replace an existing dst. The check and the rename are not atomic, but
// nothing else writes into the locked folder.
func moveFile(src, dst string) error {
	if taken, err := exists(dst); err != nil {
		return err
	} else if taken {
		return fmt.Errorf("%s already exists", dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(src, dst)
}

// sidecars lists the names an XMP sidecar of p may have: x.jpg.xmp and x.xmp.
func sidecars(p string) []string {
	return []string{p + ".xmp", strings.TrimSuffix(p, filepath.Ext(p)) + ".xmp"}
}

// removeFile deletes p and reports whether it was there.
func removeFile(p string) (bool, error) {
	err := os.Remove(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// mounted reports whether dir has any entries. An unmounted /Volumes/...
// leaves an empty directory behind. Nothing could be moved out of it anyway,
// since every source would be missing, but each of those failures would use
// up an attempt.
func mounted(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	return len(names) > 0, err
}

func exists(p string) (bool, error) {
	_, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
