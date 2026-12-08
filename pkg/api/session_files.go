package api

import (
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
)

func (s *Server) sessionFilesDir(id string) string {
	return mediaredact.SessionDir(s.dataDir, id)
}

func (s *Server) openSessionFileRoot(c *gin.Context, kind string) (*os.Root, error) {
	id := c.Param("id")
	if !safeSessionPathElement(id) {
		return nil, durable.NewError(durable.CodeInvalidArgument, "session_files", "invalid session ID", nil)
	}
	if s.durableStore == nil {
		return nil, durable.NewError(durable.CodeInvalidState, "session_files", "durable session store unavailable", nil)
	}
	if _, err := s.durableStore.GetSession(c.Request.Context(), id); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(mediaredact.SessionDir(s.dataDir, id))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(kind)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fs.ErrNotExist
	}
	return root.OpenRoot(kind)
}

func writeSessionFileError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		writeDurableError(c, durable.NewError(durable.CodeNotFound, "session_files", "file not found", nil))
	case durable.IsCode(err, durable.CodeNotFound), durable.IsCode(err, durable.CodeInvalidArgument), durable.IsCode(err, durable.CodeInvalidState):
		writeDurableError(c, err)
	default:
		writeDurableError(c, durable.NewError(durable.CodeIndeterminate, "session_files", "cannot access session files", err))
	}
}

func (s *Server) handleV1ListFiles(c *gin.Context) {
	files := []schema.SessionFile{}
	root, err := s.openSessionFileRoot(c, "outputs")
	if errors.Is(err, fs.ErrNotExist) {
		c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": files})
		return
	}
	if err != nil {
		writeSessionFileError(c, err)
		return
	}
	defer root.Close()
	files, err = listOutputFiles(root)
	if err != nil {
		writeSessionFileError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": files})
}

// Go 1.24.2 can lose the parent prefix when DirEntry.Info follows
// OpenRoot. Read names only and resolve metadata through the open root.
func listOutputFiles(root *os.Root) ([]schema.SessionFile, error) {
	files := []schema.SessionFile{}
	dirs := []string{"."}
	for len(dirs) > 0 {
		dir := dirs[len(dirs)-1]
		dirs = dirs[:len(dirs)-1]
		names, err := outputDirNames(root, filepath.FromSlash(dir))
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			name = path.Join(dir, name)
			if !validOutputPath(name) {
				continue
			}
			info, err := root.Lstat(filepath.FromSlash(name))
			if errors.Is(err, fs.ErrNotExist) {
				continue // The producing session may still be writing.
			}
			if err != nil {
				return nil, err
			}
			switch {
			case info.IsDir():
				dirs = append(dirs, name)
			case info.Mode().IsRegular() && singlyLinked(info):
				files = append(files, schema.SessionFile{Path: name, ByteLength: info.Size()})
			}
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func outputDirNames(root *os.Root, dir string) ([]string, error) {
	info, err := root.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	file, err := root.OpenFile(dir, os.O_RDONLY|sessionFileNonblock, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.Join(err, file.Close())
	}
	names, err := file.Readdirnames(-1)
	return names, errors.Join(err, file.Close())
}

func validOutputPath(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:\x00")
}

func (s *Server) handleV1DownloadFile(c *gin.Context) {
	name := strings.TrimPrefix(c.Param("path"), "/")
	if !validOutputPath(name) {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "session_files", "invalid file path", nil))
		return
	}
	s.serveSessionFile(c, "outputs", name)
}

func (s *Server) handleV1DownloadMedia(c *gin.Context) {
	digest := c.Param("sha")
	if !mediaredact.ValidDigest(digest) {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "session_files", "invalid SHA-256 digest", nil))
		return
	}
	if s.durableStore != nil {
		if stored, err := s.durableStore.GetSession(c.Request.Context(), c.Param("id")); err == nil && discardsMedia(stored) {
			writeDurableError(c, durable.NewError(durable.CodeNotFound, "session_files", "media was discarded: this session set discard_media", nil))
			return
		}
	}
	s.serveSessionFile(c, "media", digest)
}

func (s *Server) serveSessionFile(c *gin.Context, kind, name string) {
	root, err := s.openSessionFileRoot(c, kind)
	if err != nil {
		writeSessionFileError(c, err)
		return
	}
	defer root.Close()
	name = filepath.FromSlash(name)
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		writeSessionFileError(c, fs.ErrNotExist)
		return
	}
	file, err := root.OpenFile(name, os.O_RDONLY|sessionFileNonblock, 0)
	if err != nil {
		writeSessionFileError(c, fs.ErrNotExist)
		return
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) || (kind == "outputs" && !singlyLinked(opened)) {
		writeSessionFileError(c, fs.ErrNotExist)
		return
	}
	filename := path.Base(filepath.ToSlash(name))
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	c.Header("Content-Type", "application/octet-stream")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	http.ServeContent(c.Writer, c.Request, filename, opened.ModTime(), file)
}
