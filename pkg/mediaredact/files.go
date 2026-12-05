package mediaredact

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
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

// maxRecordLine bounds one buffered line. Provider records carry at most a
// few tens of megabytes of base64 per line; anything longer is refused rather
// than buffered.
const maxRecordLine = 256 << 20

// ErrLineTooLong reports a record line above maxRecordLine.
var ErrLineTooLong = errors.New("record line exceeds 256 MiB")

// redactLines streams src to dst one line at a time, redacting each line.
// Lines without media are copied byte for byte.
func redactLines(dst io.Writer, src io.Reader, mode Mode) (payloads int, written int64, err error) {
	reader := bufio.NewReaderSize(src, 1<<20)
	var line []byte
	for {
		line = line[:0]
		var readErr error
		for {
			var chunk []byte
			chunk, readErr = reader.ReadSlice('\n')
			if len(line)+len(chunk) > maxRecordLine {
				return payloads, written, ErrLineTooLong
			}
			line = append(line, chunk...)
			if !errors.Is(readErr, bufio.ErrBufferFull) {
				break
			}
		}
		if len(line) > 0 {
			body := bytes.TrimSuffix(line, []byte{'\n'})
			redacted, count := Redact(body, mode)
			payloads += count
			n, err := dst.Write(redacted)
			written += int64(n)
			if err != nil {
				return payloads, written, err
			}
			if len(body) < len(line) {
				n, err := dst.Write([]byte{'\n'})
				written += int64(n)
				if err != nil {
					return payloads, written, err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return payloads, written, nil
		}
		if readErr != nil {
			return payloads, written, readErr
		}
	}
}

// isMediaHead reports whether the first bytes of a file sniff as media.
func isMediaHead(head []byte) bool {
	return len(head) > 0 && isMediaType(sniff(head))
}

// FilterTar copies a tar stream from src to dst, redacting JSON record entries
// in mode and dropping entries whose content is media. Entries are streamed:
// only the first 512 bytes are held to sniff media, and redacted records are
// spooled to a private temporary file to learn their new size.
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
		head := make([]byte, 512)
		n, err := io.ReadFull(reader, head)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return report, err
		}
		head = head[:n]
		report.FilesScanned++
		report.BytesBefore += header.Size
		if isMediaHead(head) {
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return report, err
			}
			report.FilesRemoved++
			continue
		}
		body := io.MultiReader(bytes.NewReader(head), reader)
		if !IsRecordFile(header.Name) {
			if err := writer.WriteHeader(header); err != nil {
				return report, err
			}
			if _, err := io.Copy(writer, body); err != nil {
				return report, err
			}
			report.BytesAfter += header.Size
			continue
		}
		size, payloads, err := filterTarRecord(writer, header, body, mode)
		if err != nil {
			return report, fmt.Errorf("filter tar entry %s: %w", header.Name, err)
		}
		if payloads > 0 {
			report.FilesRewritten++
			report.Payloads += payloads
		}
		report.BytesAfter += size
	}
	return report, writer.Close()
}

func filterTarRecord(writer *tar.Writer, header *tar.Header, body io.Reader, mode Mode) (int64, int, error) {
	spool, err := os.CreateTemp("", "agentd-redact-*")
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		_ = spool.Close()
		_ = os.Remove(spool.Name())
	}()
	buffered := bufio.NewWriterSize(spool, 1<<20)
	payloads, written, err := redactLines(buffered, body, mode)
	if err != nil {
		return 0, 0, err
	}
	if err := buffered.Flush(); err != nil {
		return 0, 0, err
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return 0, 0, err
	}
	copyHeader := *header
	copyHeader.Size = written
	if err := writer.WriteHeader(&copyHeader); err != nil {
		return 0, 0, err
	}
	if _, err := io.CopyN(writer, spool, written); err != nil {
		return 0, 0, err
	}
	return written, payloads, nil
}
