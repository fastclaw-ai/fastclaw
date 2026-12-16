package setup

import (
	"archive/zip"
	"bytes"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fastclaw-ai/fastclaw/internal/agent"
	"github.com/fastclaw-ai/fastclaw/internal/auth"
	"github.com/fastclaw-ai/fastclaw/internal/config"
	"github.com/fastclaw-ai/fastclaw/internal/skills"
	"github.com/fastclaw-ai/fastclaw/internal/users"
)

// --- My skills: the caller's own skills, end users included ---
//
// A person's skills live in their personal layer
// (~/.fastclaw/users/<uid>/skills, object-store owner _user_<uid>), which
// the agent loop loads for every turn that person chats in, with any agent
// (agent.SkillsLoader.WithUserID with the chatter). So uploading here makes
// a skill usable in their own conversations only.
//
// An upload is a whole skill folder: SKILL.md plus whatever it carries
// (references, templates, images, scripts). It may take any name; it
// overrides only that person's view. A personal skill never reaches the
// sandbox's /skills, so it is never given configured keys.
//
// The routes are the console's own, with ?scope=user (an end user is the
// api key's app_user named by X-Fastclaw-End-User):
//
//   GET    /api/skills?scope=user          → [{name,description,type,envSpec?,source}]
//                                             the caller's skills merged with the product's and
//                                             the global ones (mine > product > system, one per name)
//   POST   /api/skills/upload?scope=user   multipart `file`: a .zip holding a SKILL.md
//                                             (end users: handleUploadMySkill's checks and caps)
//   DELETE /api/skills/{name}?scope=user

const (
	maxMySkills       = 20
	maxMySkillUpload  = 12 << 20 // request body
	maxMySkillBytes   = 10 << 20 // all files, uncompressed
	maxMySkillFiles   = 200
	maxMySkillMDBytes = 256 << 10
)

var mySkillNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

func mySkillError(w http.ResponseWriter, status int, code, detail string) {
	body := map[string]any{"ok": false, "error": code, "code": code}
	if detail != "" {
		body["detail"] = detail
	}
	jsonResponse(w, status, body)
}

// mySkillsCaller is the person whose skills a request manages: the signed-in
// user, or the end user a product acts for. Channel accounts have none.
func (s *Server) mySkillsCaller(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	ident, ok := auth.FromContext(r.Context())
	uid := ident.EffectiveUserID()
	if !ok || uid == "" {
		mySkillError(w, http.StatusUnauthorized, "unauthorized", "")
		return "", "", false
	}
	if ident.Role == users.RoleChannelUser {
		mySkillError(w, http.StatusForbidden, "forbidden", "")
		return "", "", false
	}
	dir, err := userSkillsDir(uid)
	if err != nil {
		mySkillError(w, http.StatusInternalServerError, "internal", "")
		return "", "", false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		mySkillError(w, http.StatusInternalServerError, "internal", "")
		return "", "", false
	}
	// Another replica may have the latest copy.
	if s.workspaceStore != nil {
		if err := skills.HydrateSkillsDown(r.Context(), s.workspaceStore, skills.UserSkillOwner(uid), dir); err != nil {
			slog.Warn("my skills: hydrate", "user", uid, "error", err)
		}
	}
	return uid, dir, true
}

type mySkillView struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Files       int    `json:"files"`
	Bytes       int64  `json:"bytes"`
	UpdatedAt   int64  `json:"updatedAt"`
	// Source is the layer the skill comes from: "mine" (the caller's own,
	// deletable), "product" (the account that owns the product's agents)
	// or "system" (the deployment's global skills).
	Source string `json:"source"`
}

func readMySkills(dir, source string) []mySkillView {
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer dirRoot.Close()

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []mySkillView
	for _, e := range entries {
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		skillRoot, err := dirRoot.OpenRoot(e.Name())
		if err != nil {
			continue
		}
		mdInfo, lerr := skillRoot.Lstat("SKILL.md")
		if lerr != nil || mdInfo.Mode()&os.ModeSymlink != 0 || !mdInfo.Mode().IsRegular() {
			skillRoot.Close()
			continue
		}
		data, err := skillRoot.ReadFile("SKILL.md")
		if err != nil {
			skillRoot.Close()
			continue
		}
		v := mySkillView{Name: e.Name(), Source: source}
		if fm, _ := agent.SplitSkillFrontmatter(data); fm != nil {
			v.Description = fm.Description
		}
		var latest time.Time
		_ = fs.WalkDir(skillRoot.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
				return nil
			}
			if info, err := d.Info(); err == nil {
				v.Files++
				v.Bytes += info.Size()
				if info.ModTime().After(latest) {
					latest = info.ModTime()
				}
			}
			return nil
		})
		skillRoot.Close()
		v.UpdatedAt = latest.UnixMilli()
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// listUserScopeSkills answers GET /api/skills?scope=user: the skills the
// caller's conversations use, along the chain the agent loop loads them
// (chatter > owner > global; an agent's own skills depend on the agent,
// so they aren't listed). One entry per name, from the highest layer
// that has it, with its "source": mine (the caller's own, deletable),
// product (the api key's owner — the product's skills — for an end user)
// or system (the deployment's global skills).
func (s *Server) listUserScopeSkills(w http.ResponseWriter, r *http.Request) {
	uid, dir, ok := s.mySkillsCaller(w, r)
	if !ok {
		return
	}
	endUser := isEndUserCaller(r)
	out := []map[string]any{}
	seen := map[string]bool{}
	add := func(list []map[string]any, source string) {
		for _, m := range list {
			name, _ := m["name"].(string)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			m["source"] = source
			if endUser {
				delete(m, "location") // a host path
			}
			out = append(out, m)
		}
	}
	add(scanSkillsDir(dir), "mine")
	ident, _ := auth.FromContext(r.Context())
	if owner := ident.AppUserID; owner != "" && owner != uid && agent.SafeSkillOwnerID(owner) {
		if ownerDir, err := userSkillsDir(owner); err == nil {
			if s.workspaceStore != nil {
				if err := skills.HydrateSkillsDown(r.Context(), s.workspaceStore, skills.UserSkillOwner(owner), ownerDir); err != nil {
					slog.Warn("user skills: owner hydrate", "owner", owner, "error", err)
				}
			}
			add(scanSkillsDir(ownerDir), "product")
		}
	}
	if home, err := config.HomeDir(); err == nil {
		globalDir := filepath.Join(home, "skills")
		if s.workspaceStore != nil {
			if err := skills.HydrateSkillsDown(r.Context(), s.workspaceStore, skills.GlobalSkillOwner, globalDir, agent.BundledSkillNames()...); err != nil {
				slog.Warn("user skills: global hydrate", "error", err)
			}
		}
		add(scanSkillsDir(globalDir), "system")
	}
	jsonResponse(w, http.StatusOK, out)
}

// mySkillUpload is a checked upload: relative path → content.
type mySkillUpload struct {
	name  string
	files map[string][]byte
}

// parseMySkillUpload reads a zip holding a skill (or a bare SKILL.md). The
// skill is the folder of the shallowest SKILL.md in the zip — the zip's root,
// a wrapping folder, or any subfolder — taken whole: templates, images and
// scripts included. Everything outside that folder is left out. The
// returned code names what's wrong.
func parseMySkillUpload(filename string, data []byte) (*mySkillUpload, string, string) {
	files := map[string][]byte{}
	top := ""
	if strings.EqualFold(path.Ext(filename), ".md") {
		files["SKILL.md"] = data
		top = strings.TrimSuffix(path.Base(filename), path.Ext(filename))
	} else {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, "invalid_file", ""
		}
		root, depth, ambiguous := "", -1, false
		for _, f := range zr.File {
			if f.FileInfo().IsDir() || skipZipEntry(f.Name) || path.Base(f.Name) != "SKILL.md" {
				continue
			}
			clean := path.Clean(f.Name)
			dir := path.Dir(clean)
			if dir == "." {
				dir = ""
			}
			n := strings.Count(clean, "/")
			switch {
			case depth < 0 || n < depth:
				root, depth, ambiguous = dir, n, false
			case n == depth && dir != root:
				ambiguous = true
			}
		}
		if depth < 0 {
			return nil, "no_skill_md", ""
		}
		if ambiguous {
			return nil, "multiple_skills", ""
		}
		prefix := ""
		if root != "" {
			prefix = root + "/"
			top = path.Base(root)
		}
		var total, read int64
		for _, f := range zr.File {
			if f.FileInfo().IsDir() || skipZipEntry(f.Name) {
				continue
			}
			name := path.Clean(f.Name)
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			rel := strings.TrimPrefix(name, prefix)
			if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) ||
				strings.HasPrefix(f.Name, "/") || f.Mode()&os.ModeSymlink != 0 {
				return nil, "file_not_allowed", f.Name
			}
			if len(files) >= maxMySkillFiles {
				return nil, "too_many_files", ""
			}
			total += int64(f.UncompressedSize64)
			if total > maxMySkillBytes {
				return nil, "too_large", ""
			}
			rc, err := f.Open()
			if err != nil {
				return nil, "invalid_file", ""
			}
			// Headers can understate sizes: read no more than what's left.
			left := maxMySkillBytes - read
			content, err := io.ReadAll(io.LimitReader(rc, left+1))
			rc.Close()
			if err != nil || int64(len(content)) > left {
				return nil, "too_large", ""
			}
			read += int64(len(content))
			files[rel] = content
		}
	}

	var total int
	for _, content := range files {
		total += len(content)
	}
	if total > maxMySkillBytes {
		return nil, "too_large", ""
	}
	md, ok := files["SKILL.md"]
	if !ok {
		return nil, "no_skill_md", ""
	}
	if len(md) > maxMySkillMDBytes {
		return nil, "too_large", "SKILL.md"
	}
	if !utf8.Valid(md) {
		return nil, "invalid_frontmatter", ""
	}
	fm, _ := agent.SplitSkillFrontmatter(md)
	if fm == nil || strings.TrimSpace(fm.Description) == "" {
		return nil, "invalid_frontmatter", ""
	}
	name := ""
	for _, candidate := range []string{fm.Name, top} {
		c := strings.ToLower(strings.TrimSpace(candidate))
		if mySkillNameRE.MatchString(c) {
			name = c
			break
		}
	}
	if name == "" {
		return nil, "invalid_name", ""
	}
	return &mySkillUpload{name: name, files: files}, "", ""
}

// skipZipEntry: archive and OS clutter, never part of a skill.
func skipZipEntry(name string) bool {
	if strings.HasPrefix(name, "__MACOSX/") {
		return true
	}
	base := path.Base(name)
	if base == ".DS_Store" || strings.HasPrefix(base, "._") {
		return true
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

func (s *Server) handleUploadMySkill(w http.ResponseWriter, r *http.Request) {
	if !s.requireWritable(w, r) {
		return
	}
	uid, dir, ok := s.mySkillsCaller(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMySkillUpload)
	if err := r.ParseMultipartForm(maxMySkillUpload); err != nil {
		mySkillError(w, http.StatusBadRequest, "too_large", "")
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		mySkillError(w, http.StatusBadRequest, "invalid_file", "")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxMySkillUpload+1))
	if err != nil || len(data) > maxMySkillUpload {
		mySkillError(w, http.StatusBadRequest, "too_large", "")
		return
	}
	up, code, detail := parseMySkillUpload(hdr.Filename, data)
	if code != "" {
		mySkillError(w, http.StatusBadRequest, code, detail)
		return
	}
	existing := readMySkills(dir, "mine")
	replacing := false
	for _, e := range existing {
		if e.Name == up.name {
			replacing = true
		}
	}
	if !replacing && len(existing) >= maxMySkills {
		mySkillError(w, http.StatusBadRequest, "too_many", "")
		return
	}

	// Write beside the skills folder, then swap it in whole.
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".skill-upload-")
	if err != nil {
		mySkillError(w, http.StatusInternalServerError, "internal", "")
		return
	}
	defer os.RemoveAll(tmp)
	for rel, content := range up.files {
		dest := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			mySkillError(w, http.StatusInternalServerError, "internal", "")
			return
		}
		if err := os.WriteFile(dest, content, 0o644); err != nil {
			mySkillError(w, http.StatusInternalServerError, "internal", "")
			return
		}
	}
	final := filepath.Join(dir, up.name)
	if err := os.RemoveAll(final); err != nil {
		mySkillError(w, http.StatusInternalServerError, "internal", "")
		return
	}
	if err := os.Rename(tmp, final); err != nil {
		mySkillError(w, http.StatusInternalServerError, "internal", "")
		return
	}

	if s.workspaceStore != nil {
		owner := skills.UserSkillOwner(uid)
		if replacing {
			if err := skills.DeleteSkillUp(r.Context(), s.workspaceStore, owner, up.name); err != nil {
				slog.Warn("my skills: drop old copy", "user", uid, "skill", up.name, "error", err)
			}
		}
		if err := skills.SyncSkillUp(r.Context(), s.workspaceStore, owner, up.name, dir); err != nil {
			slog.Warn("my skills: mirror", "user", uid, "skill", up.name, "error", err)
		}
	}
	slog.Info("my skill uploaded", "user", uid, "skill", up.name, "files", len(up.files), "replaced", replacing)
	for _, v := range readMySkills(dir, "mine") {
		if v.Name == up.name {
			jsonResponse(w, http.StatusOK, map[string]any{"skill": v, "replaced": replacing})
			return
		}
	}
	mySkillError(w, http.StatusInternalServerError, "internal", "")
}

func (s *Server) handleDeleteMySkill(w http.ResponseWriter, r *http.Request) {
	if !s.requireWritable(w, r) {
		return
	}
	name := r.PathValue("name")
	if !mySkillNameRE.MatchString(name) && sanitizeSkillName(name) != name {
		mySkillError(w, http.StatusBadRequest, "invalid_name", "")
		return
	}
	uid, dir, ok := s.mySkillsCaller(w, r)
	if !ok {
		return
	}
	target := filepath.Join(dir, name)
	if _, err := os.Stat(filepath.Join(target, "SKILL.md")); err != nil {
		mySkillError(w, http.StatusNotFound, "not_found", "")
		return
	}
	if err := os.RemoveAll(target); err != nil {
		mySkillError(w, http.StatusInternalServerError, "internal", "")
		return
	}
	if s.workspaceStore != nil {
		if err := skills.DeleteSkillUp(r.Context(), s.workspaceStore, skills.UserSkillOwner(uid), name); err != nil {
			slog.Warn("my skills: delete remote", "user", uid, "skill", name, "error", err)
		}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true})
}
