package wiki

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
)

// WriteFile atomically replaces the content of the file at path.
// The data is written to a temporary file in the same folder which is then renamed,
// so readers never see a partially written file. The mode of an existing file is kept.
func WriteFile(path string, data []byte) error {
	return WriteFileFrom(path, bytes.NewReader(data))
}

// WriteFileFrom is WriteFile with the content from a reader, which is not held in memory.
func WriteFileFrom(path string, data io.Reader) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err = io.Copy(tmp, data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	// the content is on disk before the rename replaces the old file: a crash leaves the old
	// version or the new one, never an empty file
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// FileSHA256 returns the sha256 of a file in lowercase hex
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
