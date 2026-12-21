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
	return writeFileFrom(path, data, false)
}

// WriteFileDurable is WriteFileFrom that syncs the new content to disk before the rename, so a
// crash leaves the old version or the new one, never an empty file. For uploaded files, which
// exist nowhere else on the server; pages and states are written without it, they can be
// recovered from the Automerge state and git, and they are written often.
func WriteFileDurable(path string, data io.Reader) error {
	return writeFileFrom(path, data, true)
}

func writeFileFrom(path string, data io.Reader, durable bool) error {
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
	if durable {
		if err = tmp.Sync(); err != nil {
			_ = tmp.Close()
			return err
		}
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
