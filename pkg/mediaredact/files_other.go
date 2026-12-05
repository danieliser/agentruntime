//go:build !unix

package mediaredact

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// RewriteFile redacts every line of a regular file in place through a
// temporary file in the same directory. Symlinks are refused.
func RewriteFile(path string, mode Mode) (FileReport, error) {
	report := FileReport{FilesScanned: 1}
	info, err := os.Lstat(path)
	if err != nil {
		return report, err
	}
	if !info.Mode().IsRegular() {
		return report, fmt.Errorf("redact %s: not a regular file", path)
	}
	report.BytesBefore, report.BytesAfter = info.Size(), info.Size()
	source, err := os.Open(path)
	if err != nil {
		return report, err
	}
	defer source.Close()
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".redact-*")
	if err != nil {
		return report, err
	}
	tempPath, keep := temp.Name(), false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = os.Remove(tempPath)
		}
	}()
	writer := bufio.NewWriterSize(temp, 1<<20)
	payloads, written, err := redactLines(writer, source, mode)
	if err != nil || payloads == 0 {
		report.Payloads = payloads
		return report, err
	}
	report.Payloads = payloads
	if err := writer.Flush(); err != nil {
		return report, err
	}
	if err := temp.Close(); err != nil {
		return report, err
	}
	_ = os.Chmod(tempPath, info.Mode().Perm())
	if err := os.Chtimes(tempPath, info.ModTime(), info.ModTime()); err != nil {
		return report, err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return report, err
	}
	keep = true
	report.FilesRewritten, report.BytesAfter = 1, written
	return report, nil
}

// IsMediaFile reports whether a regular file's content sniffs as media.
func IsMediaFile(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	return isMediaHead(head[:n]), nil
}

// RedactTree redacts a tree in place without following symlinks.
func RedactTree(root string, mode Mode, removeMedia bool) (FileReport, error) {
	var report FileReport
	if info, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return report, nil
	} else if err != nil || !info.IsDir() {
		return report, fmt.Errorf("redact %s: not a directory", root)
	}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() || !entry.Type().IsRegular() {
			return nil
		}
		if IsRecordFile(entry.Name()) {
			fileReport, err := RewriteFile(path, mode)
			report.Add(fileReport)
			return err
		}
		if !removeMedia {
			return nil
		}
		media, err := IsMediaFile(path)
		if err != nil || !media {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		report.FilesScanned++
		report.FilesRemoved++
		report.BytesBefore += info.Size()
		return nil
	})
	return report, err
}
