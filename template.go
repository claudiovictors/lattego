package latte

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"text/template/parse"
	"time"
)

// reloadCheckInterval is how often (at most) template files are checked for changes
// when Config.ReloadTemplates is enabled.
const reloadCheckInterval = 500 * time.Millisecond

// compiledTemplates is an immutable snapshot of the parsed template set.
// A reload builds a new snapshot and swaps it atomically, so requests never
// see a half-parsed set and rendering never takes a lock.
type compiledTemplates struct {
	root   *template.Template            // shared/all templates (flat mode) or shared base
	pages  map[string]*template.Template // per-page clones (layout mode): name -> executable template
	byName map[string]*template.Template // direct name lookup for flat mode
	mtimes map[string]time.Time          // file path -> modification time at parse time
	cache  sync.Map                      // requested name -> resolved *template.Template
}

// resolve finds a template in flat mode by exact name, then with ".html" appended, then by base name.
func (c *compiledTemplates) resolve(name string) *template.Template {
	if c == nil {
		return nil
	}
	if c.pages != nil {
		if t := lookupTemplateName(c.pages, name); t != nil {
			return t
		}
		// allow rendering a shared/layout template directly
		if c.root != nil {
			return lookupRootTemplate(c.root, name)
		}
		return nil
	}
	if c.root == nil {
		return nil
	}
	if t := lookupRootTemplate(c.root, name); t != nil {
		return t
	}
	return nil
}

func lookupTemplateName(m map[string]*template.Template, name string) *template.Template {
	if t, ok := m[name]; ok {
		return t
	}
	if !strings.HasSuffix(name, ".html") {
		if t, ok := m[name+".html"]; ok {
			return t
		}
	}
	norm := filepath.ToSlash(name)
	if t, ok := m[norm]; ok {
		return t
	}
	if !strings.HasSuffix(norm, ".html") {
		if t, ok := m[norm+".html"]; ok {
			return t
		}
	}
	base := filepath.Base(name)
	if t, ok := m[base]; ok {
		return t
	}
	if !strings.HasSuffix(base, ".html") {
		if t, ok := m[base+".html"]; ok {
			return t
		}
	}
	// fallback: match by basename across nested keys (e.g. "transactions" -> "pages/transactions.html")
	want := base
	if !strings.HasSuffix(want, ".html") {
		want += ".html"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if filepath.Base(k) == want {
			return m[k]
		}
	}
	// final fallback: suffix match on full relative path
	want2 := strings.TrimSuffix(norm, ".html")
	for _, k := range keys {
		k2 := strings.TrimSuffix(filepath.ToSlash(k), ".html")
		if k2 == want2 || strings.HasSuffix(k2, "/"+want2) {
			return m[k]
		}
	}
	return nil
}

func lookupRootTemplate(root *template.Template, name string) *template.Template {
	t := root.Lookup(name)
	if t == nil && !strings.HasSuffix(name, ".html") {
		t = root.Lookup(name + ".html")
	}
	if t == nil {
		base := filepath.Base(name)
		t = root.Lookup(base)
		if t == nil && !strings.HasSuffix(base, ".html") {
			t = root.Lookup(base + ".html")
		}
	}
	if t == nil {
		norm := filepath.ToSlash(name)
		t = root.Lookup(norm)
		if t == nil && !strings.HasSuffix(norm, ".html") {
			t = root.Lookup(norm + ".html")
		}
	}
	return t
}

// templateEngine parses templates once and, in reload mode, re-parses them only when files change.
type templateEngine struct {
	pattern string
	funcs   template.FuncMap
	reload  bool

	current   atomic.Pointer[compiledTemplates]
	lastCheck atomic.Int64 // unix nanoseconds of the last change check
	compileMu sync.Mutex   // serializes recompiles
}

func newTemplateEngine(pattern string, userFuncs template.FuncMap, reload bool) (*templateEngine, error) {
	funcs := defaultTemplateFuncs()
	for k, v := range userFuncs {
		funcs[k] = v
	}
	eng := &templateEngine{pattern: pattern, funcs: funcs, reload: reload}
	if err := eng.compile(); err != nil {
		return nil, err
	}
	eng.lastCheck.Store(time.Now().UnixNano())
	return eng, nil
}

// defaultTemplateFuncs are the helpers available in every template.
func defaultTemplateFuncs() template.FuncMap {
	return template.FuncMap{
		"upper": strings.ToUpper,
		"lower": strings.ToLower,
		"trim":  strings.TrimSpace,
		// safeHTML marks a string as trusted HTML. Never use it with user input.
		"safeHTML": func(s string) template.HTML {
			return template.HTML(s)
		},
		// json embeds a value as a JavaScript literal, e.g. <script>const d = {{json .Data}}</script>.
		"json": func(v any) template.JS {
			b, err := json.Marshal(v)
			if err != nil {
				return template.JS("null")
			}
			return template.JS(b)
		},
		"now":  time.Now,
		"year": func() int { return time.Now().Year() },
		"formatDate": func(t time.Time, layout string) string {
			return t.Format(layout)
		},
		// contains reports whether substr is within s.
		"contains": strings.Contains,
		// hasPrefix/hasSuffix are handy in layouts/navigation.
		"hasPrefix": strings.HasPrefix,
		"hasSuffix": strings.HasSuffix,
		// join joins string slices.
		"join": strings.Join,
		// sprintf formats a string.
		"sprintf": fmt.Sprintf,
	}
}

type templateFile struct {
	path string
	name string // relative, slash-separated
	role string // layout, shared, page
}

func classifyTemplateRole(name string) string {
	clean := filepath.ToSlash(name)
	parts := strings.Split(clean, "/")
	role := "page"
	for _, p := range parts {
		switch strings.ToLower(p) {
		case "layouts", "layout":
			return "layout"
		case "components", "component", "partials", "partial", "shared", "includes":
			role = "shared"
		}
	}
	return role
}

func hasLayoutStructure(files []templateFile) bool {
	for _, f := range files {
		if f.role == "layout" || f.role == "shared" {
			return true
		}
		// also treat nested pages as layout-mode signal
		if strings.Contains(filepath.ToSlash(f.name), "/") {
			// nested structure (e.g. pages/index.html) benefits from layout-mode
			// but only if there is more than one top-level dir; handled below.
		}
	}
	// nested directories with html files (like pages/) are a strong signal
	dirs := map[string]bool{}
	for _, f := range files {
		parts := strings.Split(filepath.ToSlash(f.name), "/")
		if len(parts) > 1 {
			dirs[parts[0]] = true
		}
	}
	return len(dirs) > 0
}

// compile parses every file matched by the pattern into a new snapshot.
// Templates are named by their path relative to the pattern's base directory
// (e.g. "index.html", "pages/transactions.html").
func (e *templateEngine) compile() error {
	files, baseDir, err := resolveTemplateFiles(e.pattern)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("latte: no template files matched pattern %q", e.pattern)
	}

	sort.Strings(files)

	mtimes := make(map[string]time.Time, len(files))
	tfiles := make([]templateFile, 0, len(files))
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			return fmt.Errorf("latte: stat template %q: %w", f, err)
		}
		name := filepath.ToSlash(f)
		if baseDir != "" {
			if rel, err := filepath.Rel(baseDir, f); err == nil {
				name = filepath.ToSlash(rel)
			}
		}
		name = strings.TrimPrefix(name, "./")
		tfiles = append(tfiles, templateFile{path: f, name: name, role: classifyTemplateRole(name)})
		mtimes[f] = info.ModTime()
	}

	snap := &compiledTemplates{mtimes: mtimes}

	if !hasLayoutStructure(tfiles) {
		// Flat mode (backward compatible): parse all templates into one root.
		root := template.New("").Funcs(e.funcs)
		for _, tf := range tfiles {
			raw, err := os.ReadFile(tf.path)
			if err != nil {
				return fmt.Errorf("latte: read template %q: %w", tf.path, err)
			}
			if _, err := root.New(tf.name).Parse(string(raw)); err != nil {
				return fmt.Errorf("latte: parse template %q: %w", tf.name, err)
			}
		}
		snap.root = root
		e.current.Store(snap)
		return nil
	}

	// Layout mode: build a shared root (layouts/components/partials) and a per-page
	// clone so pages can define the same block names (e.g. "content") without colliding.
	sharedRoot := template.New("").Funcs(e.funcs)
	pages := make(map[string]*template.Template)

	// First pass: parse shared/layout templates into the shared root.
	for _, tf := range tfiles {
		if tf.role == "page" {
			continue
		}
		raw, err := os.ReadFile(tf.path)
		if err != nil {
			return fmt.Errorf("latte: read template %q: %w", tf.path, err)
		}
		if _, err := sharedRoot.New(tf.name).Parse(string(raw)); err != nil {
			return fmt.Errorf("latte: parse template %q: %w", tf.name, err)
		}
	}

	// Second pass: clone shared root per page and parse the page.
	for _, tf := range tfiles {
		if tf.role != "page" {
			continue
		}
		raw, err := os.ReadFile(tf.path)
		if err != nil {
			return fmt.Errorf("latte: read template %q: %w", tf.path, err)
		}
		clone, err := sharedRoot.Clone()
		if err != nil {
			return fmt.Errorf("latte: clone templates for %q: %w", tf.name, err)
		}
		t, err := clone.New(tf.name).Parse(string(raw))
		if err != nil {
			return fmt.Errorf("latte: parse template %q: %w", tf.name, err)
		}
		pages[tf.name] = t
	}

	snap.root = sharedRoot
	snap.pages = pages
	e.current.Store(snap)
	return nil
}

// maybeReload checks for changed files at most once per reloadCheckInterval,
// and only one goroutine performs each check; the others render immediately.
func (e *templateEngine) maybeReload() error {
	now := time.Now().UnixNano()
	last := e.lastCheck.Load()
	if now-last < int64(reloadCheckInterval) {
		return nil
	}
	if !e.lastCheck.CompareAndSwap(last, now) {
		return nil // another goroutine is already checking
	}
	if !e.changed() {
		return nil
	}
	e.compileMu.Lock()
	defer e.compileMu.Unlock()
	return e.compile()
}

// changed reports whether files were added, removed or modified since the last compile.
func (e *templateEngine) changed() bool {
	cur := e.current.Load()
	if cur == nil {
		return true
	}
	files, _, err := resolveTemplateFiles(e.pattern)
	if err != nil {
		return false
	}
	if len(files) != len(cur.mtimes) {
		return true
	}
	for _, f := range files {
		old, ok := cur.mtimes[f]
		if !ok {
			return true
		}
		info, err := os.Stat(f)
		if err != nil || !info.ModTime().Equal(old) {
			return true
		}
	}
	return false
}

// render executes the named template into w.
// If a reload fails (e.g. a syntax error while editing), the error is
// returned and the last good templates stay loaded.
func (e *templateEngine) render(w io.Writer, name string, data any) error {
	if e.reload {
		if err := e.maybeReload(); err != nil {
			return err
		}
	}

	cur := e.current.Load()
	if cur == nil {
		return fmt.Errorf("latte: templates not initialized")
	}

	if v, ok := cur.cache.Load(name); ok {
		return executeTemplate(v.(*template.Template), w, data)
	}
	t := cur.resolve(name)
	if t == nil {
		return fmt.Errorf("latte: template %q not found", name)
	}
	cur.cache.Store(name, t)
	return executeTemplate(t, w, data)
}

func executeTemplate(t *template.Template, w io.Writer, data any) error {
	// If the template's own root is empty (file only contains {{define}} blocks),
	// try common entrypoint names defined by layouts/pages.
	if isEmptyTemplate(t) {
		for _, entry := range []string{"main", "base", "layout", "app", "root", "index.html", "layouts/main.html", "layouts/base.html", "layouts/app.html"} {
			if et := t.Lookup(entry); et != nil && !isEmptyTemplate(et) {
				return t.ExecuteTemplate(w, entry, data)
			}
		}
		// Fallback: execute the first associated layout template that has a non-empty root.
		// This covers layouts that are plain HTML files (no {{define "main"}} wrapper)
		// which include {{template "content" .}}.
		candidates := t.Templates()
		names := make([]string, 0, len(candidates))
		byName := make(map[string]*template.Template, len(candidates))
		for _, et := range candidates {
			if et == nil || et.Name() == t.Name() || isEmptyTemplate(et) {
				continue
			}
			byName[et.Name()] = et
			names = append(names, et.Name())
		}
		sort.Strings(names)
		// Prefer layouts/* names
		for _, n := range names {
			name := filepath.ToSlash(n)
			if strings.HasPrefix(name, "layouts/") || strings.HasPrefix(name, "layout/") {
				return t.ExecuteTemplate(w, n, data)
			}
		}
		// Then any other non-empty template (excluding the page itself)
		for _, n := range names {
			name := filepath.ToSlash(n)
			if strings.Contains(name, "/") {
				return t.ExecuteTemplate(w, n, data)
			}
		}
		// fallback: try executing the template anyway (may produce empty output but not crash)
	}
	return t.Execute(w, data)
}

func isEmptyTemplate(t *template.Template) bool {
	if t == nil || t.Tree == nil || t.Tree.Root == nil {
		return true
	}
	if len(t.Tree.Root.Nodes) == 0 {
		return true
	}
	// A template that contains only whitespace text nodes (e.g. a trailing
	// newline outside {{define}} blocks) is effectively empty. Treating it as
	// empty lets executeTemplate fall back to a layout entrypoint.
	for _, n := range t.Tree.Root.Nodes {
		text, ok := n.(*parse.TextNode)
		if !ok {
			return false
		}
		if len(strings.TrimSpace(string(text.Text))) > 0 {
			return false
		}
	}
	return true
}

// resolveTemplateFiles expands the View pattern. It supports normal globs
// ("views/*.html"), recursive ones ("views/**/*.html"), and directory roots
// ("views", "views/") which are treated as "views/**/*.html".
func resolveTemplateFiles(pattern string) (files []string, baseDir string, err error) {
	clean := filepath.Clean(pattern)

	// If the pattern is a directory, walk it recursively for *.html files.
	if info, statErr := os.Stat(clean); statErr == nil && info.IsDir() {
		baseDir = clean
		err = filepath.WalkDir(clean, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") {
				return nil
			}
			matched, matchErr := filepath.Match("*.html", name)
			if matchErr != nil {
				return matchErr
			}
			if matched {
				files = append(files, path)
			}
			return nil
		})
		return files, baseDir, err
	}

	if idx := strings.Index(clean, "**"); idx != -1 {
		rootDir := strings.TrimRight(clean[:idx], string(filepath.Separator))
		if rootDir == "" {
			rootDir = "."
		}
		suffixPattern := strings.TrimLeft(clean[idx+2:], string(filepath.Separator))
		if suffixPattern == "" {
			suffixPattern = "*.html"
		}
		err = filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			matched, matchErr := filepath.Match(suffixPattern, d.Name())
			if matchErr != nil {
				return matchErr
			}
			if matched {
				files = append(files, path)
			}
			return nil
		})
		return files, rootDir, err
	}

	files, err = filepath.Glob(clean)
	if err != nil {
		return nil, "", err
	}
	// Also include recursive matches for patterns like "views/*.html" so nested
	// layouts/components/pages work without requiring "**/*.html".
	base := filepath.Dir(clean)
	pat := filepath.Base(clean)
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		seen[f] = struct{}{}
	}
	_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		// skip files already matched at top-level? we include all depths
		matched, matchErr := filepath.Match(pat, d.Name())
		if matchErr != nil || !matched {
			return nil
		}
		// avoid adding the same top-level file twice
		if _, ok := seen[path]; ok {
			return nil
		}
		// only add nested files (extra beyond glob) to preserve compat but enable layouts
		if filepath.Dir(path) != base {
			files = append(files, path)
		}
		return nil
	})
	return files, base, nil
}
