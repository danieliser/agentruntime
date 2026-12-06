package api

import (
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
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
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil // The producing session may still be writing.
			}
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() && singlyLinked(info) {
				files = append(files, schema.SessionFile{Path: name, ByteLength: info.Size()})
			}
		}
		return nil
	})
	if err != nil {
		writeSessionFileError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": files})
}

func (s *Server) handleV1DownloadFile(c *gin.Context) {
	name := strings.TrimPrefix(c.Param("path"), "/")
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") {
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
