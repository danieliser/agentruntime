package mediaredact

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// FileReport summarizes redaction over files.
type FileReport struct {
	FilesScanned   int   `json:"files_scanned"`
	FilesRewritten int   `json:"files_rewritten"`
	FilesRemoved   int   `json:"files_removed"`
	Payloads       int   `json:"payloads"`
	BytesBefore    int64 `json:"bytes_before"`
	BytesAfter     int64 `json:"bytes_after"`
}

// Add accumulates another report.
func (report *FileReport) Add(other FileReport) {
	report.FilesScanned += other.FilesScanned
	report.FilesRewritten += other.FilesRewritten
	report.FilesRemoved += other.FilesRemoved
	report.Payloads += other.Payloads
	report.BytesBefore += other.BytesBefore
	report.BytesAfter += other.BytesAfter
}

// IsRecordFile reports whether name is a newline-delimited or single JSON
// record file that RewriteFile understands.
func IsRecordFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".json", ".jsonl", ".ndjson":
		return true
	default:
		return false
	}
}

// RewriteFile redacts every line of a regular file in place. The rewrite goes
// to a private temporary file in the same directory and replaces the original
// atomically, keeping its mode and modification time. Symlinks are refused.
func RewriteFile(path string, mode Mode) (FileReport, error) {
	report := FileReport{FilesScanned: 1}
	info, err := os.Lstat(path)
	if err != nil {
		return report, err
	}
	if !info.Mode().IsRegular() {
		return report, fmt.Errorf("redact %s: not a regular file", path)
	}
	report.BytesBefore = info.Size()
	report.BytesAfter = info.Size()
	source, err := os.Open(path)
	if err != nil {
		return report, err
	}
	defer source.Close()
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".redact-*")
	if err != nil {
		return report, err
	}
	tempPath := temp.Name()
	keep := false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = os.Remove(tempPath)
		}
	}()
	if err := temp.Chmod(info.Mode().Perm()); err != nil {
		return report, err
	}
	reader := bufio.NewReaderSize(source, 1<<20)
	writer := bufio.NewWriterSize(temp, 1<<20)
	var written int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			body := bytes.TrimSuffix(line, []byte{'\n'})
			redacted, count := Redact(body, mode)
			report.Payloads += count
			n, err := writer.Write(redacted)
			written += int64(n)
			if err != nil {
				return report, err
			}
			if len(body) < len(line) {
				if err := writer.WriteByte('\n'); err != nil {
					return report, err
				}
				written++
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return report, readErr
		}
	}
	if report.Payloads == 0 {
		return report, nil
	}
	if err := writer.Flush(); err != nil {
		return report, err
	}
	if err := temp.Sync(); err != nil {
		return report, err
	}
	if err := temp.Close(); err != nil {
		return report, err
	}
	if err := os.Chtimes(tempPath, info.ModTime(), info.ModTime()); err != nil {
		return report, err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return report, err
	}
	keep = true
	report.FilesRewritten = 1
	report.BytesAfter = written
	return report, nil
}

// IsMediaFile reports whether a regular file's content sniffs as image,
// audio, video or PDF.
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
	return n > 0 && isMediaType(sniff(head[:n])), nil
}

// RedactTree redacts a provider home or state tree in place: JSON record files
// are rewritten in mode, and files whose content is media are removed when
// removeMedia is set. Symlinks are never followed or changed.
func RedactTree(root string, mode Mode, removeMedia bool) (FileReport, error) {
	var report FileReport
	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return report, nil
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

// maxTarRecordBytes bounds one buffered transcript entry while filtering.
const maxTarRecordBytes = 1 << 30

// FilterTar copies a tar stream from src to dst, redacting JSON record entries
// in mode and dropping entries whose content is media. Other entries are
// copied unchanged.
func FilterTar(dst io.Writer, src io.Reader, mode Mode) (FileReport, error) {
	var report FileReport
	reader := tar.NewReader(src)
	writer := tar.NewWriter(dst)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return report, err
		}
		if header.Typeflag != tar.TypeReg {
			if err := writer.WriteHeader(header); err != nil {
				return report, err
			}
			if _, err := io.Copy(writer, reader); err != nil {
				return report, err
			}
			continue
		}
		if header.Size > maxTarRecordBytes {
			return report, fmt.Errorf("filter tar: entry %s exceeds %d bytes", header.Name, maxTarRecordBytes)
		}
		content, err := io.ReadAll(io.LimitReader(reader, maxTarRecordBytes+1))
		if err != nil {
			return report, err
		}
		report.FilesScanned++
		report.BytesBefore += int64(len(content))
		if isMediaType(sniff(content)) {
			report.FilesRemoved++
			continue
		}
		if IsRecordFile(header.Name) {
			redacted, count := LinesCount(content, mode)
			if count > 0 {
				report.FilesRewritten++
				report.Payloads += count
				content = redacted
			}
		}
		copyHeader := *header
		copyHeader.Size = int64(len(content))
		if err := writer.WriteHeader(&copyHeader); err != nil {
			return report, err
		}
		if _, err := writer.Write(content); err != nil {
			return report, err
		}
		report.BytesAfter += int64(len(content))
	}
	return report, writer.Close()
}
