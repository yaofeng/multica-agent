package web

import (
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
)

func defaultUsername() string {
	if current, err := user.Current(); err == nil && current.Username != "" {
		return current.Username
	}
	if name := os.Getenv("USER"); name != "" {
		return name
	}
	return "unknown"
}

// ensurePrivateDir validates dir without weakening or rewriting an existing
// directory's permissions. Only directories created by this call are set to
// 0700; pre-existing host directories (for example ~/.claude or
// ~/.multica/profiles/<profile>) keep their original mode.
func ensurePrivateDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("directory is empty")
	}
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink directory")
		}
		if !info.IsDir() {
			return fmt.Errorf("not a directory")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// ensureStrictPrivateDir is used only for Web-owned secret/TLS/state
// directories whose permissions belong to this service. Existing directories
// are tightened to 0700; host Harness directories never go through it.
func ensureStrictPrivateDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("directory is empty")
	}
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink directory")
		}
		if !info.IsDir() {
			return fmt.Errorf("not a directory")
		}
		if info.Mode().Perm() != 0o700 {
			if err := os.Chmod(dir, 0o700); err != nil {
				return err
			}
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// writePrivateFileAtomic writes data to a temporary file in the target
// directory, syncs it, then renames it over path. Existing files get mode 0600.
func writePrivateFileAtomic(path string, data []byte) error {
	return writePrivateFileAtomicMode(path, data, 0o600)
}

// writePrivateFileAtomicMode creates the temporary file with the final
// permission bits before publishing it by rename. There is no post-rename
// chmod window: either the complete file is published with the requested mode
// or the existing target is left untouched.
func writePrivateFileAtomicMode(path string, data []byte, mode os.FileMode) error {
	return writePrivateFileAtomicModeChecked(path, data, mode, nil)
}

// writePrivateFileAtomicModeChecked prepares the replacement with its final
// mode and syncs it before running check immediately prior to rename. If check
// fails, the temporary file is removed and the existing target is untouched.
// POSIX has no compare-and-swap rename, so a residual compare-to-rename window
// remains where another process could still replace the target between check
// and os.Rename; the check is kept synchronous and adjacent to rename to
// minimize that window, and callers still verify the published content by
// readback where required.
func writePrivateFileAtomicModeChecked(path string, data []byte, mode os.FileMode, check func() error) error {
	if mode&^os.ModePerm != 0 {
		return fmt.Errorf("invalid atomic file mode %v", mode)
	}
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to replace symlink %s", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to replace non-regular file %s", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if dirHandle, err := os.Open(dir); err == nil {
		_ = dirHandle.Sync()
		_ = dirHandle.Close()
	}
	return nil
}

// writePrivateFileCreate writes a new private file atomically without ever
// replacing an existing path. It returns an error wrapping os.ErrExist when
// the target already exists (including when another writer wins a race).
func writePrivateFileCreate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink %s", path)
		}
		return fmt.Errorf("%w: %s", os.ErrExist, path)
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".create.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Link(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		if os.IsExist(err) {
			return fmt.Errorf("%w: %s", os.ErrExist, path)
		}
		return err
	}
	_ = os.Remove(tmpName)
	if dirHandle, err := os.Open(dir); err == nil {
		_ = dirHandle.Sync()
		_ = dirHandle.Close()
	}
	return nil
}

func ensurePrivateFileMode(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlink %s", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file %s", path)
	}
	if info.Mode().Perm() != 0o600 {
		return os.Chmod(path, 0o600)
	}
	return nil
}

func readLimitedFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file %s", path)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("file %s is too large", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data := make([]byte, 0, info.Size())
	buf := make([]byte, 4096)
	for {
		n, readErr := file.Read(buf)
		if n > 0 {
			if int64(len(data)+n) > limit {
				return nil, fmt.Errorf("file %s is too large", path)
			}
			data = append(data, buf[:n]...)
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, readErr
		}
	}
	return data, nil
}
