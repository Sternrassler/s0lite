package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type MemoryItem struct {
	ID        string   `json:"id"`
	Scope     string   `json:"scope"`
	ProjectID string   `json:"project_id,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	Content   string   `json:"content"`
	Tags      []string `json:"tags,omitempty"`
	Source    string   `json:"source,omitempty"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at,omitempty"`
	ReadOnly  bool     `json:"read_only,omitempty"`
	Path      string   `json:"-"`
}

type Store struct {
	mu      sync.Mutex
	root    string
	sources []string
}

func NewStore(root string, sources []string) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("--root is required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "global"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "projects"), 0o700); err != nil {
		return nil, err
	}
	var absSources []string
	for _, s := range sources {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		a, err := filepath.Abs(s)
		if err == nil {
			absSources = append(absSources, a)
		}
	}
	return &Store{root: absRoot, sources: absSources}, nil
}

func stableID(prefix, rel string) string {
	sum := sha256.Sum256([]byte(prefix + ":" + rel))
	return hex.EncodeToString(sum[:8])
}

func formatFrontmatter(kind, source string, tags []string, content string) string {
	var meta []string
	if k := strings.TrimSpace(kind); k != "" {
		meta = append(meta, "kind: "+k)
	}
	if s := strings.TrimSpace(source); s != "" {
		meta = append(meta, "source: "+s)
	}
	var cleanTags []string
	for _, t := range tags {
		if tt := strings.TrimSpace(t); tt != "" {
			cleanTags = append(cleanTags, tt)
		}
	}
	if len(cleanTags) > 0 {
		meta = append(meta, "tags: "+strings.Join(cleanTags, ", "))
	}
	if len(meta) == 0 {
		return content
	}
	return "---\n" + strings.Join(meta, "\n") + "\n---\n" + content
}

func parseFrontmatter(raw string) (kind, source string, tags []string, body string) {
	if !strings.HasPrefix(raw, "---\n") {
		return "", "", nil, raw
	}
	rest := raw[4:]
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		return "", "", nil, raw
	}
	header := rest[:idx]
	body = rest[idx+5:]
	valid := false
	for _, line := range strings.Split(header, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "kind":
			kind = v
			valid = true
		case "source":
			source = v
			valid = true
		case "tags":
			for _, part := range strings.Split(v, ",") {
				if tt := strings.TrimSpace(part); tt != "" {
					tags = append(tags, tt)
				}
			}
			valid = true
		}
	}
	if !valid {
		return "", "", nil, raw
	}
	return kind, source, tags, body
}

func readMarkdownItem(path, baseDir, rel, scope, projectID string, fi fs.FileInfo, readOnly bool) (MemoryItem, bool) {
	if !strings.HasSuffix(strings.ToLower(fi.Name()), ".md") {
		return MemoryItem{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return MemoryItem{}, false
	}
	id := strings.TrimSuffix(filepath.Base(path), ".md")
	if readOnly {
		id = "ro-" + stableID(baseDir, rel)
	}
	kind, fmSource, tags, body := parseFrontmatter(string(data))
	srcName := rel
	if fmSource != "" {
		srcName = fmSource
	}
	return MemoryItem{
		ID:        id,
		Scope:     scope,
		ProjectID: projectID,
		Kind:      kind,
		Content:   body,
		Tags:      tags,
		Source:    srcName,
		CreatedAt: fi.ModTime().UTC().Format(time.RFC3339),
		ReadOnly:  readOnly,
		Path:      path,
	}, true
}

func (s *Store) scanRoot(dir, scope, projectID string, readOnly bool) []MemoryItem {
	var items []MemoryItem
	info, err := os.Stat(dir)
	if err != nil {
		return items
	}
	if !info.IsDir() {
		if item, ok := readMarkdownItem(dir, filepath.Dir(dir), info.Name(), scope, projectID, info, readOnly); ok {
			items = append(items, item)
		}
		return items
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == ".venv" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		if item, ok := readMarkdownItem(path, dir, rel, scope, projectID, fi, readOnly); ok {
			items = append(items, item)
		}
		return nil
	})
	return items
}

func (s *Store) allItems(scope, projectID string) []MemoryItem {
	var out []MemoryItem
	if scope == "global" || scope == "all" || scope == "" {
		out = append(out, s.scanRoot(filepath.Join(s.root, "global"), "global", "", false)...)
		for _, src := range s.sources {
			out = append(out, s.scanRoot(src, "global", "", true)...)
		}
	}
	if scope == "project" || scope == "all" || scope == "" {
		if projectID != "" {
			out = append(out, s.scanRoot(filepath.Join(s.root, "projects", projectID), "project", projectID, false)...)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *Store) scopeDir(scope, projectID string) (string, error) {
	switch scope {
	case "global":
		return filepath.Join(s.root, "global"), nil
	case "project":
		if projectID == "" || strings.ContainsAny(projectID, `/\..`) {
			return "", fmt.Errorf("invalid project_id")
		}
		return filepath.Join(s.root, "projects", projectID), nil
	default:
		return "", fmt.Errorf("invalid scope %q", scope)
	}
}

func (s *Store) Recall(query, scope, projectID, kind string, limit int) map[string]any {
	if limit <= 0 {
		limit = 10
	}
	q := strings.ToLower(strings.TrimSpace(query))
	terms := strings.Fields(q)
	kindFilter := strings.ToLower(strings.TrimSpace(kind))
	type scoredItem struct {
		item  MemoryItem
		score int
	}
	var scored []scoredItem
	for _, it := range s.allItems(scope, projectID) {
		if kindFilter != "" && !strings.EqualFold(it.Kind, kindFilter) {
			continue
		}
		if len(terms) == 0 {
			scored = append(scored, scoredItem{item: it, score: 1})
			continue
		}
		hay := strings.ToLower(it.Content + " " + it.Source + " " + it.ID + " " + it.Kind + " " + strings.Join(it.Tags, " "))
		score := 0
		for _, t := range terms {
			if strings.Contains(hay, t) {
				score++
			}
		}
		if score > 0 {
			scored = append(scored, scoredItem{item: it, score: score})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		if scored[i].item.CreatedAt != scored[j].item.CreatedAt {
			return scored[i].item.CreatedAt > scored[j].item.CreatedAt
		}
		return scored[i].item.ID < scored[j].item.ID
	})
	hits := make([]MemoryItem, 0, min(len(scored), limit))
	for i := 0; i < len(scored) && i < limit; i++ {
		hits = append(hits, scored[i].item)
	}
	return map[string]any{"items": hits}
}

func (s *Store) List(scope, projectID, kind string, limit, offset int) map[string]any {
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	all := s.allItems(scope, projectID)
	if kindFilter := strings.ToLower(strings.TrimSpace(kind)); kindFilter != "" {
		filtered := make([]MemoryItem, 0, len(all))
		for _, it := range all {
			if strings.EqualFold(it.Kind, kindFilter) {
				filtered = append(filtered, it)
			}
		}
		all = filtered
	}
	total := len(all)
	if offset >= total {
		return map[string]any{"items": []MemoryItem{}, "total": total, "offset": offset}
	}
	end := offset + limit
	if end > total {
		end = total
	}
	res := map[string]any{"items": all[offset:end], "total": total, "offset": offset}
	if end < total {
		res["next_offset"] = end
	}
	return res
}

func (s *Store) Get(id, scope, projectID string) (map[string]any, error) {
	for _, it := range s.allItems(scope, projectID) {
		if it.ID == id {
			return map[string]any{"item": it}, nil
		}
	}
	return nil, fmt.Errorf("not_found: %s", id)
}

func (s *Store) Remember(content, scope, projectID, kind, source string, tags []string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.scopeDir(scope, projectID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	id := fmt.Sprintf("mem-%d-%s", now.Unix(), stableID(scope, content)[:8])
	p := filepath.Join(dir, id+".md")
	data := formatFrontmatter(kind, source, tags, content)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		return nil, err
	}
	return map[string]any{
		"item": MemoryItem{
			ID:        id,
			Scope:     scope,
			ProjectID: projectID,
			Kind:      kind,
			Content:   content,
			Tags:      tags,
			Source:    source,
			CreatedAt: now.Format(time.RFC3339),
		},
	}, nil
}

func (s *Store) Update(id, scope, projectID, content string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(id, "ro-") {
		return nil, fmt.Errorf("permission_denied: read-only source item cannot be updated")
	}
	dir, err := s.scopeDir(scope, projectID)
	if err != nil {
		return nil, err
	}
	p := filepath.Join(dir, id+".md")
	if _, err := os.Stat(p); err != nil {
		return nil, fmt.Errorf("not_found: %s", id)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	return map[string]any{
		"item": MemoryItem{
			ID:        id,
			Scope:     scope,
			ProjectID: projectID,
			Content:   content,
			CreatedAt: now,
			UpdatedAt: now,
		},
	}, nil
}

func (s *Store) Forget(id, scope, projectID string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(id, "ro-") {
		return nil, fmt.Errorf("permission_denied: read-only source item cannot be deleted")
	}
	dir, err := s.scopeDir(scope, projectID)
	if err != nil {
		return nil, err
	}
	p := filepath.Join(dir, id+".md")
	if err := os.Remove(p); err != nil {
		return nil, fmt.Errorf("not_found: %s", id)
	}
	_, gitErr := os.Stat(filepath.Join(s.root, ".git"))
	return map[string]any{
		"id":               id,
		"deleted":          true,
		"history_retained": gitErr == nil,
	}, nil
}

func (s *Store) Consolidate(scope, projectID string) map[string]any {
	items := s.allItems(scope, projectID)
	roCount := 0
	for _, it := range items {
		if it.ReadOnly {
			roCount++
		}
	}
	return map[string]any{
		"dry_run":           true,
		"total_items":       len(items),
		"read_only_sources": len(s.sources),
		"read_only_items":   roCount,
		"proposals":         []string{},
	}
}

func (s *Store) Health() map[string]any {
	return map[string]any{
		"ok":                true,
		"backend":           "memory-mcp-markdown",
		"version":           "0.1.0",
		"root":              s.root,
		"read_only_sources": len(s.sources),
	}
}

// --- Minimal JSON-RPC 2.0 MCP Stdio Server ---

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func toolDef(name, desc string) map[string]any {
	return map[string]any{
		"name":        name,
		"description": desc,
		"inputSchema": map[string]any{"type": "object"},
	}
}

func strSliceOf(m map[string]any, key string) []string {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, it := range arr {
		if s, ok := it.(string); ok {
			if ss := strings.TrimSpace(s); ss != "" {
				out = append(out, ss)
			}
		}
	}
	return out
}

func strOf(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return strings.TrimSpace(v)
}

func intOf(m map[string]any, k string, def int) int {
	if f, ok := m[k].(float64); ok {
		return int(f)
	}
	return def
}

func handleRequest(store *Store, req rpcReq) *rpcResp {
	if len(req.ID) == 0 {
		return nil
	}
	switch req.Method {
	case "initialize":
		return &rpcResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "memory-mcp-markdown", "version": "0.1.0"},
			},
		}
	case "tools/list":
		return &rpcResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": []map[string]any{
					toolDef("recall", "Search memories across central brain and read-only sources"),
					toolDef("remember", "Write a new memory into the central brain"),
					toolDef("forget", "Remove a memory from the central brain"),
					toolDef("list", "List memories across central brain and read-only sources"),
					toolDef("get", "Get a single memory by ID"),
					toolDef("update", "Update a writable memory in the central brain"),
					toolDef("consolidate", "Read-only consolidation report (dry_run: true)"),
					toolDef("health", "Report adapter status and configured read-only sources"),
				},
			},
		}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return &rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcErr{Code: -32602, Message: err.Error()}}
		}
		var out any
		var err error
		scope := strOf(p.Arguments, "scope")
		pid := strOf(p.Arguments, "project_id")
		switch p.Name {
		case "recall":
			out = store.Recall(strOf(p.Arguments, "query"), scope, pid, strOf(p.Arguments, "kind"), intOf(p.Arguments, "limit", 10))
		case "list":
			out = store.List(scope, pid, strOf(p.Arguments, "kind"), intOf(p.Arguments, "limit", 20), intOf(p.Arguments, "offset", 0))
		case "get":
			out, err = store.Get(strOf(p.Arguments, "id"), scope, pid)
		case "remember":
			out, err = store.Remember(strOf(p.Arguments, "content"), scope, pid, strOf(p.Arguments, "kind"), strOf(p.Arguments, "source"), strSliceOf(p.Arguments, "tags"))
		case "update":
			out, err = store.Update(strOf(p.Arguments, "id"), scope, pid, strOf(p.Arguments, "content"))
		case "forget":
			out, err = store.Forget(strOf(p.Arguments, "id"), scope, pid)
		case "consolidate":
			out = store.Consolidate(scope, pid)
		case "health":
			out = store.Health()
		default:
			err = fmt.Errorf("unknown tool %q", p.Name)
		}
		if err != nil {
			return &rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcErr{Code: -32000, Message: err.Error()}}
		}
		b, _ := json.Marshal(out)
		return &rpcResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": string(b)}},
			},
		}
	default:
		return &rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	}
}

func serve(store *Store, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(w)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcReq
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if resp := handleRequest(store, req); resp != nil {
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

func main() {
	root := flag.String("root", "", "Central writable brain directory")
	var sources multiFlag
	flag.Var(&sources, "source", "Additional read-only brain/wiki directory or markdown file (repeatable)")
	flag.Parse()

	store, err := NewStore(*root, sources)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memory-mcp-markdown: %v\n", err)
		os.Exit(1)
	}
	if err := serve(store, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "memory-mcp-markdown: %v\n", err)
		os.Exit(1)
	}
}
