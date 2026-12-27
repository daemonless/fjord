package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/stack"
)

const maxStackIconBytes = 512 * 1024

var pngMagicBytes = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// copyStackIcon copies a catalog icon file into a stack dir as icon.<ext>, so
// the stack keeps its picture after the app leaves the catalog or the catalog
// source is removed. No icon, or a failed copy, is not an error -- the UI
// falls back to a letter tile.
func copyStackIcon(dir, src string) {
	if src == "" {
		return
	}
	data, err := os.ReadFile(src)
	if err != nil || len(data) == 0 {
		return
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(src), "."))
	if !stack.IsIconExt("." + ext) {
		return
	}
	_, _ = writeStackIcon(dir, ext, data)
}

// backfillStackIcons gives every catalog-installed stack that has no icon file
// one from the catalog cache -- stacks installed before icons were kept with
// the stack. Best-effort, once per start.
func backfillStackIcons(m *stack.Manager, cat *catalog.Cache) {
	stacks, err := m.List()
	if err != nil {
		return
	}
	n := 0
	for _, st := range stacks {
		if st.Icon != "" || st.State == nil || st.State.Origin.AppID == "" {
			continue
		}
		if src := cat.AppIconPathFor(st.State.Origin.Catalog, st.State.Origin.AppID); src != "" {
			copyStackIcon(st.Dir, src)
			n++
		}
	}
	if n > 0 {
		log.Printf("stack icons: copied %d from the catalog cache", n)
	}
}

func iconContentType(filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	default:
		return "application/octet-stream"
	}
}

// stackIcon serves GET /api/stacks/<name>/icon from the stack dir.
func (s *server) stackIcon(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.manager.Get(name)
	if err != nil || st.Icon == "" {
		http.NotFound(w, r)
		return
	}
	// The same third-party SVG the catalog served, copied into the stack dir:
	// sandbox it the same way (catalog_handlers.go does) or opening it runs
	// its scripts in fjord's origin. Set Content-Type explicitly so nosniff
	// works even without /etc/mime.types.
	w.Header().Set("Content-Type", iconContentType(st.Icon))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, filepath.Join(st.Dir, st.Icon))
}

type stackIconRequest struct {
	Source  string `json:"source"`
	AppID   string `json:"appId"`
	Catalog string `json:"catalog"`
	Icon    string `json:"icon"`
	Slug    string `json:"slug"`
	Ext     string `json:"ext"`
	Data    string `json:"data"`
}

type resolvedStackIcon struct {
	ext  string
	data []byte
}

type stackIconError struct {
	status int
	msg    string
}

func (e *stackIconError) Error() string { return e.msg }

func (s *server) resolveStackIcon(ctx context.Context, req stackIconRequest) (*resolvedStackIcon, *stackIconError) {
	var ext string
	var data []byte
	switch req.Source {
	case "catalog":
		srcPath := ""
		if s.cat != nil {
			// Prefer the exact /catalog/... icon URL shown in the picker so
			// coalesced multi-catalog icons match what was clicked.
			if req.Icon != "" {
				srcPath = s.cat.ResolveLocalIconPath(req.Icon)
			}
			if srcPath == "" && req.AppID != "" {
				srcPath = s.cat.AppIconPathFor(req.Catalog, req.AppID)
			}
		}
		if srcPath == "" {
			return nil, &stackIconError{status: http.StatusNotFound, msg: "catalog icon not found"}
		}
		f, err := os.Open(srcPath)
		if err != nil {
			return nil, &stackIconError{status: http.StatusNotFound, msg: "catalog icon not found"}
		}
		if fi, err := f.Stat(); err != nil || fi.IsDir() {
			_ = f.Close()
			return nil, &stackIconError{status: http.StatusNotFound, msg: "catalog icon not found"}
		}
		data, err = io.ReadAll(io.LimitReader(f, maxStackIconBytes+1))
		_ = f.Close()
		if err != nil {
			return nil, &stackIconError{status: http.StatusInternalServerError, msg: "failed to read catalog icon"}
		}
		if len(data) > maxStackIconBytes {
			return nil, &stackIconError{status: http.StatusRequestEntityTooLarge, msg: "icon exceeds 512 KB limit"}
		}
		ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(srcPath), "."))
	case "dashboard-icons":
		allowedExt, ok := dashboardIconAllowlist[req.Slug]
		if !ok {
			return nil, &stackIconError{status: http.StatusBadRequest, msg: "unknown dashboard icon"}
		}
		fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		iconURL := strings.TrimRight(dashboardIconsBaseURL, "/") + "/" + allowedExt + "/" + url.PathEscape(req.Slug) + "." + allowedExt
		httpReq, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, iconURL, nil)
		if err != nil {
			return nil, &stackIconError{status: http.StatusInternalServerError, msg: "invalid icon URL"}
		}
		resp, err := dashboardIconsHTTPClient.Do(httpReq)
		if err != nil {
			log.Printf("stack icons: download %s failed: %v", req.Slug, err)
			return nil, &stackIconError{status: http.StatusBadGateway, msg: "Could not download icon from dashboard-icons. Check internet access, or upload an SVG or PNG file."}
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, &stackIconError{status: http.StatusBadGateway, msg: fmt.Sprintf("dashboard icon fetch returned %s", resp.Status)}
		}
		if resp.ContentLength > maxStackIconBytes {
			return nil, &stackIconError{status: http.StatusRequestEntityTooLarge, msg: "icon exceeds 512 KB limit"}
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, maxStackIconBytes+1))
		if err != nil {
			return nil, &stackIconError{status: http.StatusBadGateway, msg: "failed to read dashboard icon"}
		}
		if len(data) > maxStackIconBytes {
			return nil, &stackIconError{status: http.StatusRequestEntityTooLarge, msg: "icon exceeds 512 KB limit"}
		}
		ext = allowedExt
	case "upload":
		ext = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(req.Ext), "."))
		raw := strings.TrimSpace(req.Data)
		if raw == "" {
			return nil, &stackIconError{status: http.StatusBadRequest, msg: "empty icon upload"}
		}
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return nil, &stackIconError{status: http.StatusBadRequest, msg: "invalid base64 icon data"}
		}
		if len(decoded) > maxStackIconBytes {
			return nil, &stackIconError{status: http.StatusRequestEntityTooLarge, msg: "icon exceeds 512 KB limit"}
		}
		data = decoded
	default:
		return nil, &stackIconError{status: http.StatusBadRequest, msg: "unsupported icon source"}
	}

	if err := validateStackIcon(ext, data); err != nil {
		return nil, &stackIconError{status: http.StatusBadRequest, msg: err.Error()}
	}
	return &resolvedStackIcon{ext: ext, data: data}, nil
}

// stackIconPut sets a stack's custom or catalog icon via PUT /api/stacks/<name>/icon.
func (s *server) stackIconPut(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", http.StatusNotFound)
		return
	}
	var req stackIconRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "icon exceeds 512 KB limit", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}

	resolved, iconErr := s.resolveStackIcon(r.Context(), req)
	if iconErr != nil {
		http.Error(w, iconErr.msg, iconErr.status)
		return
	}
	if _, err := writeStackIcon(st.Dir, resolved.ext, resolved.data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	iconFile, iconRev := stack.IconInfo(st.Dir)
	st.Icon, st.IconRev = iconFile, iconRev
	liveSt, _ := s.live.peek(st.Name)
	if liveSt.State == "running" {
		s.syncTargets(st, liveSt)
	} else {
		s.syncStackIcon(st)
	}
	writeJSONValue(w, map[string]string{"icon": iconFile, "iconRev": iconRev})
}

// stackIconDelete handles DELETE /api/stacks/<name>/icon, resetting to the
// catalog default when available or removing the icon otherwise.
func (s *server) stackIconDelete(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", http.StatusNotFound)
		return
	}
	hadIcon := st.Icon != ""
	if err := removeStackIcons(st.Dir); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if st.State != nil && st.State.Origin.AppID != "" && s.cat != nil {
		if src := s.cat.AppIconPathFor(st.State.Origin.Catalog, st.State.Origin.AppID); src != "" {
			copyStackIcon(st.Dir, src)
		}
	}
	iconFile, iconRev := stack.IconInfo(st.Dir)
	st.Icon, st.IconRev = iconFile, iconRev
	if st.Icon != "" || hadIcon {
		liveSt, _ := s.live.peek(st.Name)
		if liveSt.State == "running" {
			s.syncTargets(st, liveSt)
		} else {
			s.syncStackIcon(st)
		}
	}
	writeJSONValue(w, map[string]string{"icon": iconFile, "iconRev": iconRev})
}

var disallowedSVGElements = map[string]bool{
	"a":                true,
	"animate":          true,
	"animatemotion":    true,
	"animatetransform": true,
	"applet":           true,
	"base":             true,
	"discard":          true,
	"embed":            true,
	"foreignobject":    true,
	"iframe":           true,
	"link":             true,
	"meta":             true,
	"object":           true,
	"script":           true,
	"set":              true,
}

func compactLower(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func hasUnsafeURI(val string) bool {
	c := compactLower(val)
	return strings.HasPrefix(c, "javascript:") ||
		strings.HasPrefix(c, "vbscript:") ||
		strings.HasPrefix(c, "data:")
}

func hasUnsafeStyle(val string) bool {
	if strings.ContainsRune(val, '\\') {
		return true
	}
	c := compactLower(val)
	if strings.Contains(c, "javascript:") ||
		strings.Contains(c, "vbscript:") ||
		strings.Contains(c, "data:") ||
		strings.Contains(c, "expression(") ||
		strings.Contains(c, "@import") {
		return true
	}
	rest := c
	for {
		idx := strings.Index(rest, "url(")
		if idx < 0 {
			break
		}
		after := strings.TrimLeft(rest[idx+len("url("):], `"'`)
		if !strings.HasPrefix(after, "#") {
			return true
		}
		rest = after
	}
	return false
}

func validateSVG(data []byte) error {
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return errors.New("invalid SVG file")
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	sawRoot := false
	depth := 0
	styleDepth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("invalid SVG file")
		}
		switch t := tok.(type) {
		case xml.Directive:
			// Block <!DOCTYPE, <!ENTITY, and all other DTD directives.
			return errors.New("SVG XML directives are not allowed")
		case xml.ProcInst:
			if strings.ToLower(t.Target) != "xml" {
				return errors.New("SVG processing instructions are not allowed")
			}
			inst := compactLower(string(t.Inst))
			if idx := strings.Index(inst, "encoding="); idx >= 0 {
				rest := strings.TrimLeft(inst[idx+len("encoding="):], `"'`)
				end := strings.IndexAny(rest, `"'`)
				enc := rest
				if end >= 0 {
					enc = rest[:end]
				}
				if enc != "utf-8" && enc != "utf8" {
					return errors.New("SVG must use UTF-8 encoding")
				}
			}
		case xml.StartElement:
			el := strings.ToLower(t.Name.Local)
			if !sawRoot {
				if el != "svg" {
					return errors.New("invalid SVG file")
				}
				sawRoot = true
			} else if depth == 0 {
				return errors.New("invalid SVG file")
			}
			if disallowedSVGElements[el] {
				return fmt.Errorf("SVG <%s> elements are not allowed", el)
			}
			if el == "style" {
				styleDepth++
			}
			for _, a := range t.Attr {
				attr := strings.ToLower(a.Name.Local)
				if strings.HasPrefix(attr, "on") {
					return errors.New("SVG event handler attributes are not allowed")
				}
				switch attr {
				case "src", "action", "formaction", "data":
					return errors.New("SVG external link attributes are not allowed")
				case "href":
					trimmed := strings.TrimSpace(a.Value)
					if !strings.HasPrefix(trimmed, "#") || hasUnsafeURI(trimmed) {
						return errors.New("SVG contains an unsafe link")
					}
				case "style":
					if hasUnsafeStyle(a.Value) {
						return errors.New("SVG contains unsafe styling")
					}
				}
			}
			depth++
		case xml.CharData:
			if styleDepth > 0 && hasUnsafeStyle(string(t)) {
				return errors.New("SVG contains unsafe styling")
			}
		case xml.EndElement:
			if strings.ToLower(t.Name.Local) == "style" && styleDepth > 0 {
				styleDepth--
			}
			depth--
		}
	}
	if !sawRoot {
		return errors.New("invalid SVG file")
	}
	return nil
}

func validateStackIcon(ext string, data []byte) error {
	if len(data) == 0 {
		return errors.New("empty icon")
	}
	if len(data) > maxStackIconBytes {
		return errors.New("icon exceeds 512 KB limit")
	}
	switch ext {
	case "png":
		if !bytes.HasPrefix(data, pngMagicBytes) {
			return errors.New("invalid PNG file")
		}
		return nil
	case "svg":
		return validateSVG(data)
	default:
		return errors.New("icon must be svg or png")
	}
}

func writeStackIcon(dir, ext string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, ".icon.tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	filename := "icon." + ext
	target := filepath.Join(dir, filename)
	if err := os.Rename(tmpPath, target); err != nil {
		return "", err
	}
	cleanupTmp = false
	matches, _ := filepath.Glob(filepath.Join(dir, "icon.*"))
	for _, m := range matches {
		if filepath.Base(m) == filename {
			continue
		}
		if fi, err := os.Stat(m); err != nil || fi.IsDir() {
			continue
		}
		if stack.IsIconExt(filepath.Ext(m)) {
			_ = os.Remove(m)
		}
	}
	return filename, nil
}

func removeStackIcons(dir string) error {
	matches, _ := filepath.Glob(filepath.Join(dir, "icon.*"))
	for _, m := range matches {
		fi, err := os.Stat(m)
		if err != nil || fi.IsDir() || !stack.IsIconExt(filepath.Ext(m)) {
			continue
		}
		if err := os.Remove(m); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
