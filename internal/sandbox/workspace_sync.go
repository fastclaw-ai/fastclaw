package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// WorkspaceStore abstracts durable storage for user workspace files.
// Implementations can be S3, MinIO, local filesystem, or database BLOBs.
type WorkspaceStore interface {
	// List returns all file paths for a user's workspace.
	List(ctx context.Context, userID string) ([]string, error)
	// Get reads a file from durable storage.
	Get(ctx context.Context, userID, path string) (io.ReadCloser, error)
	// Put writes a file to durable storage.
	Put(ctx context.Context, userID, path string, r io.Reader) error
	// Delete removes a file from durable storage.
	Delete(ctx context.Context, userID, path string) error
}

// WorkspaceSync handles hydrating a sandbox workspace from durable storage
// and flushing changes back.
type WorkspaceSync struct {
	store WorkspaceStore
}

// NewWorkspaceSync creates a sync manager.
func NewWorkspaceSync(store WorkspaceStore) *WorkspaceSync {
	return &WorkspaceSync{store: store}
}

func cleanSyncRelPath(p string) (string, error) {
	norm := filepath.ToSlash(p)
	for strings.HasPrefix(norm, "/") {
		norm = norm[1:]
	}
	clean := filepath.Clean(filepath.FromSlash(norm))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", fmt.Errorf("workspace sync: invalid path %q", p)
	}
	return clean, nil
}

func rejectSymlinksInSyncRoot(root *os.Root, rel string) error {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		info, err := root.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("workspace sync: symlink %q is not allowed", rel)
		}
	}
	return nil
}

// Hydrate downloads all workspace files for a user into a local directory.
// Called when a sandbox is first created for a user.
func (ws *WorkspaceSync) Hydrate(ctx context.Context, userID, localDir string) error {
	files, err := ws.store.List(ctx, userID)
	if err != nil {
		return fmt.Errorf("list workspace files: %w", err)
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", localDir, err)
	}
	dirRoot, err := os.OpenRoot(localDir)
	if err != nil {
		return fmt.Errorf("open local dir %s: %w", localDir, err)
	}
	defer dirRoot.Close()

	for _, path := range files {
		rel, err := cleanSyncRelPath(path)
		if err != nil {
			slog.Warn("workspace hydrate: skip unsafe path", "user", userID, "path", path, "error", err)
			continue
		}
		if err := rejectSymlinksInSyncRoot(dirRoot, rel); err != nil {
			slog.Warn("workspace hydrate: skip symlink path", "user", userID, "path", path, "error", err)
			continue
		}
		rc, err := ws.store.Get(ctx, userID, path)
		if err != nil {
			slog.Warn("workspace hydrate: skip file", "user", userID, "path", path, "error", err)
			continue
		}

		if parent := filepath.Dir(rel); parent != "." {
			if err := dirRoot.MkdirAll(parent, 0o755); err != nil {
				rc.Close()
				return fmt.Errorf("mkdir %s: %w", filepath.Join(localDir, parent), err)
			}
		}

		f, err := dirRoot.Create(rel)
		if err != nil {
			rc.Close()
			return fmt.Errorf("create %s: %w", filepath.Join(localDir, rel), err)
		}
		_, copyErr := io.Copy(f, rc)
		f.Close()
		rc.Close()
		if copyErr != nil {
			return fmt.Errorf("write %s: %w", filepath.Join(localDir, rel), copyErr)
		}
	}

	slog.Info("workspace hydrated", "user", userID, "files", len(files))
	return nil
}

// Flush uploads all regular files from a local directory to durable storage.
// Called when a sandbox is about to be destroyed. Symlinks are skipped.
func (ws *WorkspaceSync) Flush(ctx context.Context, userID, localDir string) error {
	dirRoot, err := os.OpenRoot(localDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", localDir, err)
	}
	defer dirRoot.Close()

	var count int
	err = fs.WalkDir(dirRoot.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		// Skip hidden files and known temporaries
		if strings.HasPrefix(filepath.Base(p), ".") {
			return nil
		}

		f, err := dirRoot.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()

		if err := ws.store.Put(ctx, userID, p, f); err != nil {
			slog.Warn("workspace flush: skip file", "user", userID, "path", p, "error", err)
			return nil // continue flushing other files
		}
		count++
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk %s: %w", localDir, err)
	}
	slog.Info("workspace flushed", "user", userID, "files", count)
	return nil
}

// SyncFile uploads a single file to durable storage. Called after write_file
// tool execution for real-time sync (optional — callers can batch via Flush).
func (ws *WorkspaceSync) SyncFile(ctx context.Context, userID, localDir, relPath string) error {
	rel, err := cleanSyncRelPath(relPath)
	if err != nil {
		return err
	}
	dirRoot, err := os.OpenRoot(localDir)
	if err != nil {
		return err
	}
	defer dirRoot.Close()
	if err := rejectSymlinksInSyncRoot(dirRoot, rel); err != nil {
		return err
	}
	f, err := dirRoot.Open(rel)
	if err != nil {
		return err
	}
	defer f.Close()
	return ws.store.Put(ctx, userID, filepath.ToSlash(rel), f)
}
