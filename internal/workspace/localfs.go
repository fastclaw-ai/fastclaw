package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LocalFS stores objects under a root directory, one subtree per agent. This
// is the default backend for single-host deployments — same on-disk layout
// the agent tools already use, so existing agents upgrade in place.
type LocalFS struct {
	// root is usually ~/.fastclaw/workspaces. Objects for agent foo go to
	// <root>/foo/<path>.
	root string
}

// NewLocalFS returns a LocalFS rooted at the given directory. The directory
// is created on first Put; callers don't need to pre-create it.
func NewLocalFS(root string) *LocalFS {
	return &LocalFS{root: root}
}

// Root returns the on-disk root the LocalFS was constructed with
// (typically ~/.fastclaw/workspaces). Exposed so callers that need
// to compute a host path for an external tool — e.g. "open in
// Finder" / shelling out — can join from the same anchor LocalFS
// uses internally without re-deriving it from FASTCLAW_HOME.
func (f *LocalFS) Root() string {
	return f.root
}

// LocalScopeDir implements the LocalScoper marker. Always returns
// (path, true) for LocalFS — every (agent, project, session) tuple
// has a real host directory we can reveal in Finder. S3 / R2
// implementations of Store don't implement LocalScoper, so handlers
// that probe via type-assertion get ok=false and 503 the request.
func (f *LocalFS) LocalScopeDir(agentID, projectID, sessionID string) (string, bool) {
	return f.scopeDir(agentID, projectID, sessionID), true
}

// scopeDir returns the on-disk directory for a (agent, project, session)
// scope:
//
//	pid="", sid=""   →  <root>/<agent>/                          (agent-shared)
//	pid="", sid="x"  →  <root>/<agent>/sessions/x/               (loose chat)
//	pid="p", sid=""  →  <root>/<agent>/projects/p/               (project root)
//	pid="p", sid="x" →  <root>/<agent>/projects/p/x/             (project chat)
//
// Project chats keep their own subdir inside the project so two
// concurrent chats can't collide on `notes.md`, and "move chat into
// /out of project" is a single directory rename. Sandbox containers
// for project chats mount the project root (so siblings are visible
// at `/workspace/<other-sid>/...`) but cwd into the chat's subdir
// so relative writes default to the chat's own files — see
// docker_executor.go's pool.Get.
func (f *LocalFS) scopeDir(agentID, projectID, sessionID string) string {
	switch {
	case projectID != "" && sessionID != "":
		return filepath.Join(f.root, agentID, "projects", projectID, sessionID)
	case projectID != "":
		return filepath.Join(f.root, agentID, "projects", projectID)
	case sessionID != "":
		return filepath.Join(f.root, agentID, "sessions", sessionID)
	default:
		return filepath.Join(f.root, agentID)
	}
}

func validateScopeSegment(seg string) error {
	if seg == "" {
		return nil
	}
	if seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) {
		return fmt.Errorf("workspace: invalid scope segment %q", seg)
	}
	return nil
}

func scopeSegments(agentID, projectID, sessionID string) ([]string, error) {
	for _, seg := range []string{agentID, projectID, sessionID} {
		if err := validateScopeSegment(seg); err != nil {
			return nil, err
		}
	}
	var segs []string
	if agentID != "" {
		segs = append(segs, agentID)
	}
	switch {
	case projectID != "" && sessionID != "":
		segs = append(segs, "projects", projectID, sessionID)
	case projectID != "":
		segs = append(segs, "projects", projectID)
	case sessionID != "":
		segs = append(segs, "sessions", sessionID)
	}
	return segs, nil
}

// cleanRelPath normalises a workspace-relative path and rejects any attempt
// to traverse above the scope root via "..".
func cleanRelPath(p string) (string, error) {
	norm := filepath.ToSlash(p)
	for strings.HasPrefix(norm, "/") {
		norm = norm[1:]
	}
	if norm == "" {
		return ".", nil
	}
	clean := filepath.Clean(filepath.FromSlash(norm))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", fmt.Errorf("workspace: path %q escapes scope root", p)
	}
	return clean, nil
}

// openScopeRoot opens an os.Root anchored at the (agent, project, session)
// scope dir by stepping from f.root one segment at a time and rejecting any
// symlink along the way. Because sandbox containers bind-mount scope dirs RW,
// a container could otherwise replace a nested session dir with a symlink to a
// host directory and trick a plain os.OpenRoot(scopeDir) into following it.
func (f *LocalFS) openScopeRoot(agentID, projectID, sessionID string, create bool) (*os.Root, error) {
	segs, err := scopeSegments(agentID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(f.root, 0o755); err != nil {
			return nil, err
		}
	}
	cur, err := os.OpenRoot(f.root)
	if err != nil {
		return nil, err
	}
	for _, seg := range segs {
		info, lerr := cur.Lstat(seg)
		if errors.Is(lerr, os.ErrNotExist) {
			if !create {
				cur.Close()
				return nil, os.ErrNotExist
			}
			if mkErr := cur.Mkdir(seg, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				cur.Close()
				return nil, mkErr
			}
			info, lerr = cur.Lstat(seg)
		}
		if lerr != nil {
			cur.Close()
			return nil, lerr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			cur.Close()
			return nil, fmt.Errorf("workspace: symlink in scope path %q is not allowed", seg)
		}
		next, oerr := cur.OpenRoot(seg)
		cur.Close()
		if oerr != nil {
			return nil, oerr
		}
		cur = next
	}
	return cur, nil
}

// rejectSymlinksInRoot ensures no existing component along rel inside root is
// a symbolic link. Paired with os.Root (kernel-level confinement), this blocks
// both host escapes and relative symlinks across sibling sessions under an
// agent root. When checkLeaf is false, a symlink leaf is permitted (used by
// Delete, which unlinks the symlink itself).
func rejectSymlinksInRoot(root *os.Root, rel string, checkLeaf bool) error {
	if rel == "." || rel == "" {
		return nil
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	limit := len(parts)
	if !checkLeaf {
		limit--
	}
	cur := ""
	for i := 0; i < limit; i++ {
		if parts[i] == "" || parts[i] == "." {
			continue
		}
		if cur == "" {
			cur = parts[i]
		} else {
			cur = cur + "/" + parts[i]
		}
		info, err := root.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("workspace: symlink %q is not allowed", rel)
		}
	}
	return nil
}

func (f *LocalFS) Put(ctx context.Context, agentID, projectID, sessionID, path string, r io.Reader, _ int64, _ string) error {
	rel, err := cleanRelPath(path)
	if err != nil {
		return err
	}
	root, err := f.openScopeRoot(agentID, projectID, sessionID, true)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := rejectSymlinksInRoot(root, rel, true); err != nil {
		return err
	}
	if parent := filepath.Dir(rel); parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	out, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (f *LocalFS) Get(ctx context.Context, agentID, projectID, sessionID, path string) (io.ReadCloser, error) {
	rel, err := cleanRelPath(path)
	if err != nil {
		return nil, err
	}
	root, err := f.openScopeRoot(agentID, projectID, sessionID, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := rejectSymlinksInRoot(root, rel, true); err != nil {
		return nil, err
	}
	rc, err := root.Open(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return rc, err
}

func (f *LocalFS) Stat(ctx context.Context, agentID, projectID, sessionID, path string) (*ObjectInfo, error) {
	rel, err := cleanRelPath(path)
	if err != nil {
		return nil, err
	}
	root, err := f.openScopeRoot(agentID, projectID, sessionID, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := rejectSymlinksInRoot(root, rel, true); err != nil {
		return nil, err
	}
	info, err := root.Stat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &ObjectInfo{
		Path:        path,
		Size:        info.Size(),
		ContentType: mime.TypeByExtension(filepath.Ext(path)),
		ModTime:     info.ModTime().UTC(),
	}, nil
}

// List walks files under the scope dir. With projectID and sessionID
// both empty we walk the agent root recursively — session and project
// subtrees show up with prefixes like "sessions/<id>/file.png" or
// "projects/<id>/notes.md", which is what the admin file browser wants.
// With either set we walk only that subtree.
// buildArtifactDirs are directory names pruned from workspace walks —
// build artifacts and dependency trees the agent's file machinery must
// never enumerate. Keyed by base name; matched at any depth.
var buildArtifactDirs = map[string]bool{
	"node_modules": true,
	".git":         true,
	".output":      true,
	".vite":        true,
	".next":        true,
	".turbo":       true,
	".cache":       true,
	".pnpm-store":  true,
	".wrangler":    true,
}

// IsBuildArtifactDir reports whether a directory of this base name should
// be pruned from workspace enumeration (List here, snapshot-on-evict in
// the sandbox package). Exported so both share one definition — a
// scaffolded node project's node_modules alone is tens of thousands of
// files and would swamp every consumer.
func IsBuildArtifactDir(name string) bool { return buildArtifactDirs[name] }

func (f *LocalFS) List(ctx context.Context, agentID, projectID, sessionID string) ([]ObjectInfo, error) {
	root, err := f.openScopeRoot(agentID, projectID, sessionID, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()

	var out []ObjectInfo
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return fs.SkipAll
			}
			return walkErr
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			// Prune build-artifact / dependency trees. A scaffolded node
			// project's node_modules alone is tens of thousands of files;
			// enumerating it swamps every List consumer (sandbox hydrate
			// does one write per file, list_dir floods the model, sync
			// copies it all to the durable store). The running dev server
			// reads these straight off the bind mount, so pruning them
			// here is invisible to the app. Never prune the scope root.
			if p != "." && buildArtifactDirs[d.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, ObjectInfo{
			Path:        p,
			Size:        info.Size(),
			ContentType: mime.TypeByExtension(filepath.Ext(p)),
			ModTime:     info.ModTime().UTC(),
		})
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return out, nil
}

// Move renames the source scope dir to the destination scope dir.
// LocalFS gets it for free as a single os.Rename — both source and
// destination live under the same agent root, so the kernel handles
// it atomically (within one filesystem). Refuses to clobber a
// non-empty destination so a buggy caller can't silently merge two
// chats' files; returns ErrMoveDestinationExists in that case.
//
// No-op when the source dir doesn't exist (the chat never wrote any
// workspace files yet — common for brand-new sessions). Empty
// destination dirs are removed first so MkdirAll-style placeholders
// from earlier code paths don't trip the conflict check.
func (f *LocalFS) Move(ctx context.Context, agentID, fromProjectID, fromSessionID, toProjectID, toSessionID string) error {
	srcSegs, err := scopeSegments("", fromProjectID, fromSessionID)
	if err != nil {
		return err
	}
	dstSegs, err := scopeSegments("", toProjectID, toSessionID)
	if err != nil {
		return err
	}
	if len(srcSegs) == 0 || len(dstSegs) == 0 {
		return fmt.Errorf("workspace: move requires non-root source and destination scopes")
	}
	srcRel := filepath.Join(srcSegs...)
	dstRel := filepath.Join(dstSegs...)
	if srcRel == dstRel {
		return nil
	}

	agentRoot, err := f.openScopeRoot(agentID, "", "", false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer agentRoot.Close()

	if err := rejectSymlinksInRoot(agentRoot, srcRel, true); err != nil {
		return err
	}
	if _, err := agentRoot.Lstat(srcRel); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := rejectSymlinksInRoot(agentRoot, dstRel, true); err != nil {
		return err
	}
	if info, err := agentRoot.Lstat(dstRel); err == nil {
		if info.IsDir() {
			entries, rderr := fs.ReadDir(agentRoot.FS(), filepath.ToSlash(dstRel))
			if rderr != nil {
				return rderr
			}
			if len(entries) == 0 {
				if rmErr := agentRoot.Remove(dstRel); rmErr != nil {
					return rmErr
				}
			} else {
				return ErrMoveDestinationExists
			}
		} else {
			return ErrMoveDestinationExists
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if parent := filepath.Dir(dstRel); parent != "." {
		if err := agentRoot.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	return agentRoot.Rename(srcRel, dstRel)
}

func (f *LocalFS) Delete(ctx context.Context, agentID, projectID, sessionID, path string) error {
	rel, err := cleanRelPath(path)
	if err != nil {
		return err
	}
	root, err := f.openScopeRoot(agentID, projectID, sessionID, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	if err := rejectSymlinksInRoot(root, rel, false); err != nil {
		return err
	}
	err = root.Remove(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// SignedURL is not supported for local files — there's nothing to sign. Call
// sites that need to hand a URL to a browser should fall through to the
// gateway's existing /api/agents/{id}/files/{path} endpoint, which streams
// the file over the authenticated channel.
func (f *LocalFS) SignedURL(ctx context.Context, agentID, projectID, sessionID, path string, ttl time.Duration) (string, error) {
	return "", ErrSignedURLUnsupported
}
