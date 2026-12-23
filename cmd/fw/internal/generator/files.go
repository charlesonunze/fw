package generator

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// createFiles writes files under dir, refusing to overwrite one that exists,
// and prints a line to w for each.
func createFiles(w io.Writer, dir string, files ...*projectFile) error {
	for _, file := range files {
		if err := file.write(dir); err != nil {
			return err
		}
		fmt.Fprintf(w, "  create %s\n", file.path)
	}
	return nil
}

// write creates the file under dir, refusing to overwrite one that exists.
func (f *projectFile) write(dir string) error {
	return writeFileExclusive(filepath.Join(dir, f.path), f.content, cmp.Or(f.mode, 0o644))
}

// copyFile copies the file at path to the same path under dir, with its
// permissions.
func copyFile(path, dir string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return writeFileExclusive(filepath.Join(dir, path), content, info.Mode().Perm())
}

// writeFileExclusive creates a file and the directories above it. If the
// file exists, the error is an os.ErrExist.
func writeFileExclusive(path string, content []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("create file %s without overwriting: %w", path, err)
	}
	_, err = file.Write(content)
	if err := errors.Join(err, file.Close()); err != nil {
		return errors.Join(fmt.Errorf("write file %s: %w", path, err), os.Remove(path))
	}
	return nil
}

// writeFileAtomic replaces a file, or creates it, in one step: no reader
// sees half of it, and a failure leaves the old file as it was.
func writeFileAtomic(path string, content []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	file, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create temporary file for %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(file.Name()))
		}
	}()
	_, err = file.Write(content)
	if err := errors.Join(err, file.Chmod(mode), file.Close()); err != nil {
		return fmt.Errorf("write temporary file for %s: %w", path, err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace file %s: %w", path, err)
	}
	return nil
}

// checkAbsent returns taken if something is at path, even a broken symlink.
func checkAbsent(path string, taken error) error {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return taken
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("inspect %s: %w", path, err)
	}
}

func createGeneratedDir(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent directory for %s: %w", path, err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		return fmt.Errorf("create generated directory %s: %w", path, err)
	}
	return nil
}

func cleanupGeneratedDir(path string, result *error) {
	if *result == nil {
		return
	}
	if err := os.RemoveAll(path); err != nil {
		*result = errors.Join(*result, fmt.Errorf("remove incomplete output %s: %w", path, err))
	}
}
