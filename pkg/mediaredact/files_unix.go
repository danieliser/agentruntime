//go:build unix

package mediaredact

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// Provider homes are writable by the agent they belong to, so every operation
// here is relative to an already-open directory and never follows a symlink:
// a name swapped for a symlink mid-walk is refused (O_NOFOLLOW), skipped
// (fstatat) or replaced rather than followed (renameat, unlinkat).

const maxTreeDepth = 256

func openDirNoFollow(path string) (int, error) {
	return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// RewriteFile redacts every line of a regular file in place. The rewrite is
// written to a temporary file in the same directory and renamed over the
// original, keeping its mode, owner (where permitted) and modification time;
// a file with several hard links is rewritten through its own descriptor so
// no link keeps the old content. Symlinks are refused.
func RewriteFile(path string, mode Mode) (FileReport, error) {
	dirfd, err := openDirNoFollow(filepath.Dir(path))
	if err != nil {
		return FileReport{FilesScanned: 1}, &os.PathError{Op: "open", Path: filepath.Dir(path), Err: err}
	}
	defer unix.Close(dirfd)
	return rewriteAt(dirfd, filepath.Base(path), mode)
}

func openRegularAt(dirfd int, name string, flags int) (*os.File, unix.Stat_t, error) {
	var st unix.Stat_t
	fd, err := unix.Openat(dirfd, name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, st, fmt.Errorf("redact %s: not a regular file", name)
		}
		return nil, st, &os.PathError{Op: "open", Path: name, Err: err}
	}
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, st, err
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return nil, st, fmt.Errorf("redact %s: not a regular file", name)
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return nil, st, err
	}
	return os.NewFile(uintptr(fd), name), st, nil
}

func rewriteAt(dirfd int, name string, mode Mode) (FileReport, error) {
	report := FileReport{FilesScanned: 1}
	source, st, err := openRegularAt(dirfd, name, unix.O_RDONLY)
	if err != nil {
		return report, err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return report, err
	}
	report.BytesBefore = st.Size
	report.BytesAfter = st.Size

	tempName, temp, err := createTempAt(dirfd, name)
	if err != nil {
		return report, err
	}
	keep := false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = unix.Unlinkat(dirfd, tempName, 0)
		}
	}()
	writer := bufio.NewWriterSize(temp, 1<<20)
	payloads, written, err := redactLines(writer, source, mode)
	if err != nil {
		return report, err
	}
	report.Payloads = payloads
	if payloads == 0 {
		return report, nil
	}
	if err := writer.Flush(); err != nil {
		return report, err
	}
	times := []unix.Timespec{unix.NsecToTimespec(time.Now().UnixNano()), unix.NsecToTimespec(info.ModTime().UnixNano())}

	if uint64(st.Nlink) > 1 {
		// Renaming would leave the old content under the other links.
		target, current, err := openRegularAt(dirfd, name, unix.O_WRONLY)
		if err != nil {
			return report, err
		}
		defer target.Close()
		if current.Ino != st.Ino || uint64(current.Dev) != uint64(st.Dev) {
			return report, fmt.Errorf("redact %s: file changed during rewrite", name)
		}
		if _, err := temp.Seek(0, io.SeekStart); err != nil {
			return report, err
		}
		if err := target.Truncate(0); err != nil {
			return report, err
		}
		if _, err := io.CopyN(target, temp, written); err != nil {
			return report, err
		}
		if err := target.Sync(); err != nil {
			return report, err
		}
		_ = unix.UtimesNanoAt(dirfd, name, times, unix.AT_SYMLINK_NOFOLLOW)
	} else {
		if err := temp.Chmod(info.Mode().Perm()); err != nil {
			return report, err
		}
		if err := unix.Fchown(int(temp.Fd()), int(st.Uid), int(st.Gid)); err != nil && !errors.Is(err, unix.EPERM) {
			return report, err
		}
		if err := temp.Sync(); err != nil {
			return report, err
		}
		if err := unix.UtimesNanoAt(dirfd, tempName, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return report, err
		}
		if err := unix.Renameat(dirfd, tempName, dirfd, name); err != nil {
			return report, err
		}
		keep = true
	}
	report.FilesRewritten = 1
	report.BytesAfter = written
	return report, nil
}

func createTempAt(dirfd int, name string) (string, *os.File, error) {
	base := name
	if len(base) > 180 {
		base = base[:180]
	}
	for attempt := 0; attempt < 16; attempt++ {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", nil, err
		}
		tempName := "." + base + ".redact-" + hex.EncodeToString(suffix[:])
		fd, err := unix.Openat(dirfd, tempName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return "", nil, &os.PathError{Op: "create", Path: tempName, Err: err}
		}
		return tempName, os.NewFile(uintptr(fd), tempName), nil
	}
	return "", nil, fmt.Errorf("redact %s: no temporary name available", name)
}

// IsMediaFile reports whether a regular file's content sniffs as image,
// audio, video or PDF. Symlinks are refused.
func IsMediaFile(path string) (bool, error) {
	dirfd, err := openDirNoFollow(filepath.Dir(path))
	if err != nil {
		return false, &os.PathError{Op: "open", Path: filepath.Dir(path), Err: err}
	}
	defer unix.Close(dirfd)
	return isMediaAt(dirfd, filepath.Base(path))
}

func isMediaAt(dirfd int, name string) (bool, error) {
	file, _, err := openRegularAt(dirfd, name, unix.O_RDONLY)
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

// RedactTree redacts a provider home or state tree in place: JSON record files
// are rewritten in mode, and files whose content is media are removed when
// removeMedia is set. Symlinks are never followed or changed, including a
// symlinked root.
func RedactTree(root string, mode Mode, removeMedia bool) (FileReport, error) {
	var report FileReport
	dirfd, err := openDirNoFollow(root)
	if errors.Is(err, unix.ENOENT) {
		return report, nil
	}
	if err != nil {
		return report, &os.PathError{Op: "open", Path: root, Err: err}
	}
	err = redactDirAt(dirfd, root, mode, removeMedia, &report, 0)
	return report, err
}

// redactDirAt walks one open directory and closes it.
func redactDirAt(dirfd int, label string, mode Mode, removeMedia bool, report *FileReport, depth int) error {
	dir := os.NewFile(uintptr(dirfd), label)
	defer dir.Close()
	if depth > maxTreeDepth {
		return fmt.Errorf("redact %s: directory tree deeper than %d", label, maxTreeDepth)
	}
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	var failures []error
	for _, name := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if !errors.Is(err, unix.ENOENT) {
				failures = append(failures, fmt.Errorf("%s/%s: %w", label, name, err))
			}
			continue
		}
		switch uint32(st.Mode) & unix.S_IFMT {
		case unix.S_IFDIR:
			child, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				if !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ELOOP) && !errors.Is(err, unix.ENOTDIR) {
					failures = append(failures, fmt.Errorf("%s/%s: %w", label, name, err))
				}
				continue
			}
			if err := redactDirAt(child, label+"/"+name, mode, removeMedia, report, depth+1); err != nil {
				failures = append(failures, err)
			}
		case unix.S_IFREG:
			if IsRecordFile(name) {
				fileReport, err := rewriteAt(dirfd, name, mode)
				report.Add(fileReport)
				if err != nil {
					failures = append(failures, fmt.Errorf("%s/%s: %w", label, name, err))
				}
				continue
			}
			if !removeMedia {
				continue
			}
			media, err := isMediaAt(dirfd, name)
			if err != nil || !media {
				if err != nil {
					failures = append(failures, fmt.Errorf("%s/%s: %w", label, name, err))
				}
				continue
			}
			// unlinkat removes the name itself, never a symlink's target.
			if err := unix.Unlinkat(dirfd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				failures = append(failures, fmt.Errorf("%s/%s: %w", label, name, err))
				continue
			}
			report.FilesScanned++
			report.FilesRemoved++
			report.BytesBefore += st.Size
		}
	}
	return errors.Join(failures...)
}
