package main

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML string

type app struct {
	mu    sync.Mutex
	scan  *Scan
	gen   int // bumped on every new scan; folder ids are only valid within one
	token string
	hosts map[string]bool
	home  string

	pageMu sync.Mutex
	pages  map[string]time.Time // open pages -> when each last reported in
}

func (a *app) current() (*Scan, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.scan, a.gen
}

func (a *app) startScan(path string, wholeDisk bool) error {
	s, err := startScan(path, wholeDisk)
	if err != nil {
		return err
	}
	a.mu.Lock()
	if a.scan != nil {
		a.scan.cancel()
	}
	a.scan = s
	a.gen++
	a.mu.Unlock()
	go s.run()
	return nil
}

// ---- JSON shapes ----

type statusJSON struct {
	Gen       int      `json:"gen"`
	Scanning  bool     `json:"scanning"`
	Elapsed   float64  `json:"elapsed"`
	Label     string   `json:"label"`
	Path      string   `json:"path"`
	WholeDisk bool     `json:"wholeDisk"`
	Root      int32    `json:"root"`
	Size      int64    `json:"size"`
	Files     int64    `json:"files"`
	Dirs      int64    `json:"dirs"`
	Errors    int64    `json:"errors"`
	Current   string   `json:"current"`
	Disk      DiskInfo `json:"disk"`
	Home      string   `json:"home"`
}

// nodeJSON is one slice of the chart or one row of the list.
//
//	k: "d" folder, "f" file, "s" the small files of a folder summed up,
//	   "m" everything too small to show on its own
//	i: the folder's id (for f, s and m: the folder they are in)
//	x: index of the file in its folder
//	c: files inside (d), number of small files (s), number of items (m)
//	p: the folder is still being scanned
//	h: bytes of copies inside whose space is counted at another copy
type nodeJSON struct {
	K  string      `json:"k"`
	I  int32       `json:"i"`
	X  int         `json:"x,omitempty"`
	N  string      `json:"n,omitempty"`
	S  int64       `json:"s"`
	C  int64       `json:"c,omitempty"`
	P  bool        `json:"p,omitempty"`
	F  uint8       `json:"f,omitempty"`
	H  int64       `json:"h,omitempty"`
	Ch []*nodeJSON `json:"ch,omitempty"`
}

type crumbJSON struct {
	I int32  `json:"i"`
	N string `json:"n"`
}

type viewJSON struct {
	Status statusJSON  `json:"status"`
	Path   string      `json:"path"`
	Note   string      `json:"note,omitempty"`
	Crumbs []crumbJSON `json:"crumbs"`
	Node   *nodeJSON   `json:"node"`
	List   []*nodeJSON `json:"list"`
}

type topJSON struct {
	N   string `json:"n"`
	S   int64  `json:"s"`
	I   int32  `json:"i"`
	X   int    `json:"x,omitempty"`
	Dir string `json:"dir"`
}

func (a *app) status(s *Scan, gen int) statusJSON {
	st := statusJSON{
		Gen:       gen,
		Scanning:  !s.done.Load(),
		Label:     displayPath(s.Path),
		Path:      s.Path,
		WholeDisk: s.WholeDisk,
		Root:      s.Root.id,
		Size:      s.Root.size.Load(),
		Files:     s.Root.count.Load(),
		Dirs:      s.nDirs.Load(),
		Errors:    s.nErrs.Load(),
		Disk:      s.Disk,
		Home:      a.home,
	}
	if s.WholeDisk {
		st.Label = "This Mac"
	}
	if st.Scanning {
		st.Elapsed = time.Since(s.Started).Seconds()
		if cur := s.current.Load(); cur != nil {
			st.Current = displayPath(*cur)
		}
	} else {
		st.Elapsed = time.Duration(s.duration.Load()).Seconds()
	}
	return st
}

// ---- building the tree for the page ----

type item struct {
	kind byte // 'd', 'f' or 's'
	dir  *Dir
	file int
	size int64
	name string
}

// childItems lists what is directly inside d, largest first. Items smaller
// than min are left out and summed in restSize / restCount. Callers hold
// s.tree for reading.
func childItems(d *Dir, min int64) (items []item, restSize, restCount int64) {
	for _, c := range d.dirs {
		if sz := c.size.Load(); sz >= min {
			items = append(items, item{'d', c, 0, sz, c.name})
		} else {
			restSize += sz
			restCount++
		}
	}
	for i, f := range d.files {
		if f.size >= min {
			items = append(items, item{'f', nil, i, f.size, f.name})
		} else {
			restSize += f.size
			restCount++
		}
	}
	if d.smallCount > 0 {
		if d.smallSize >= min {
			items = append(items, item{'s', nil, 0, d.smallSize, ""})
		} else {
			restSize += d.smallSize
			restCount += d.smallCount
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].size != items[j].size {
			return items[i].size > items[j].size
		}
		return items[i].name < items[j].name
	})
	return
}

func dirNode(d *Dir) *nodeJSON {
	return &nodeJSON{K: "d", I: d.id, N: d.name, S: d.size.Load(), C: d.count.Load(), P: d.pending.Load() > 0, F: d.flags, H: d.shared.Load()}
}

func itemNode(d *Dir, it item) *nodeJSON {
	switch it.kind {
	case 'd':
		return dirNode(it.dir)
	case 'f':
		return &nodeJSON{K: "f", I: d.id, X: it.file, N: it.name, S: it.size}
	default:
		return &nodeJSON{K: "s", I: d.id, S: it.size, C: d.smallCount}
	}
}

// buildTree returns d with its descendants down to depth levels. A slice
// narrower than a couple of pixels cannot be seen or clicked, so anything
// below that share of the whole (total) is merged into one "smaller items"
// node per folder; outer rings are longer and get a finer threshold.
func buildTree(d *Dir, level, depth int, total int64) *nodeJSON {
	n := dirNode(d)
	if level == depth {
		return n
	}
	min := total / int64(250+200*(level+1))
	if min < 1 {
		min = 1
	}
	items, restSize, restCount := childItems(d, min)
	for _, it := range items {
		if it.kind == 'd' {
			n.Ch = append(n.Ch, buildTree(it.dir, level+1, depth, total))
		} else {
			n.Ch = append(n.Ch, itemNode(d, it))
		}
	}
	if restSize > 0 {
		n.Ch = append(n.Ch, &nodeJSON{K: "m", I: d.id, S: restSize, C: restCount})
	}
	return n
}

const listMax = 400

func buildList(d *Dir) []*nodeJSON {
	items, _, _ := childItems(d, 0)
	var list []*nodeJSON
	var restSize, restCount int64
	for i, it := range items {
		if i < listMax {
			list = append(list, itemNode(d, it))
		} else {
			restSize += it.size
			restCount++
		}
	}
	if restCount > 0 {
		list = append(list, &nodeJSON{K: "m", I: d.id, S: restSize, C: restCount})
	}
	return list
}

func (s *Scan) crumbs(d *Dir) []crumbJSON {
	var out []crumbJSON
	for ; d != nil; d = d.parent {
		out = append(out, crumbJSON{d.id, d.name})
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// topFiles returns the n largest files found so far.
func (s *Scan) topFiles(n int) []topJSON {
	type ref struct {
		d    *Dir
		i    int
		size int64
	}
	var all []ref
	floor := int64(bigFile)
	s.tree.RLock()
	defer s.tree.RUnlock()
	for _, d := range s.index {
		for i, f := range d.files {
			if f.size >= floor {
				all = append(all, ref{d, i, f.size})
			}
		}
		// Keep the candidate list short: raise the bar to the n-th largest so far.
		if len(all) > 8*n {
			sort.Slice(all, func(i, j int) bool { return all[i].size > all[j].size })
			all = all[:n]
			floor = all[n-1].size
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].size > all[j].size })
	if len(all) > n {
		all = all[:n]
	}
	out := make([]topJSON, len(all))
	for i, r := range all {
		out[i] = topJSON{N: r.d.files[r.i].name, S: r.size, I: r.d.id, X: r.i, Dir: displayPath(s.pathOf(r.d))}
	}
	return out
}

// ---- HTTP ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// guard wraps an API handler. The page can show and reveal local file names,
// so only the page this program served may call it: the request must be for
// this host (no DNS rebinding) and carry the token embedded in the page
// (no other site can read it).
func (a *app) guard(method string, h func(w http.ResponseWriter, r *http.Request, s *Scan, gen int)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.hosts[r.Host] {
			fail(w, http.StatusForbidden, "wrong host")
			return
		}
		if r.Header.Get("X-Token") != a.token {
			fail(w, http.StatusForbidden, "missing token: reload the page")
			return
		}
		if r.Method != method {
			fail(w, http.StatusMethodNotAllowed, "wrong method")
			return
		}
		s, gen := a.current()
		h(w, r, s, gen)
	}
}

// sameScan checks that the page is talking about the scan now in memory.
func sameScan(w http.ResponseWriter, got string, gen int) bool {
	if got != strconv.Itoa(gen) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "stale", "gen": gen})
		return false
	}
	return true
}

func (a *app) handleStatus(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	writeJSON(w, 200, a.status(s, gen))
}

func (a *app) handleView(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	q := r.URL.Query()
	if !sameScan(w, q.Get("gen"), gen) {
		return
	}
	id, _ := strconv.Atoi(q.Get("id"))
	depth, _ := strconv.Atoi(q.Get("depth"))
	v, ok := a.view(s, gen, id, depth)
	if !ok {
		fail(w, http.StatusNotFound, "no such folder")
		return
	}
	writeJSON(w, 200, v)
}

// view is everything the page shows for one folder.
func (a *app) view(s *Scan, gen, id, depth int) (viewJSON, bool) {
	if depth < 1 || depth > 7 {
		depth = 5
	}
	s.tree.RLock()
	if id < 0 || id >= len(s.index) {
		s.tree.RUnlock()
		return viewJSON{}, false
	}
	d := s.index[id]
	v := viewJSON{
		Path:   displayPath(s.pathOf(d)),
		Note:   s.notes[d],
		Crumbs: s.crumbs(d),
		Node:   buildTree(d, 0, depth, d.size.Load()),
		List:   buildList(d),
	}
	s.tree.RUnlock()
	v.Status = a.status(s, gen)
	return v, true
}

func (a *app) handleTop(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	if !sameScan(w, r.URL.Query().Get("gen"), gen) {
		return
	}
	writeJSON(w, 200, map[string]any{"files": s.topFiles(200)})
}

func (a *app) handleErrors(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	s.errMu.Lock()
	paths := make([]string, len(s.errPaths))
	for i, p := range s.errPaths {
		paths[i] = displayPath(p)
	}
	s.errMu.Unlock()
	sort.Strings(paths)
	writeJSON(w, 200, map[string]any{"count": s.nErrs.Load(), "paths": paths})
}

type targetJSON struct {
	Gen int    `json:"gen"`
	K   string `json:"k"`
	I   int    `json:"i"`
	X   int    `json:"x"`
}

// target resolves what the page points at to a real path. Paths never come
// from the page itself: it can only name something this scan has found.
func (s *Scan) target(t targetJSON) (string, error) {
	s.tree.RLock()
	defer s.tree.RUnlock()
	if t.I < 0 || t.I >= len(s.index) {
		return "", errors.New("no such folder")
	}
	d := s.index[t.I]
	path := s.pathOf(d)
	if path == "" {
		return "", errors.New("this is not a single folder")
	}
	if t.K == "f" {
		if t.X < 0 || t.X >= len(d.files) {
			return "", errors.New("no such file")
		}
		return filepath.Join(path, d.files[t.X].name), nil
	}
	return path, nil
}

func (a *app) handleReveal(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	var t targetJSON
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&t); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	if !sameScan(w, strconv.Itoa(t.Gen), gen) {
		return
	}
	path, err := s.target(t)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	// A folder or a file is selected in its parent's Finder window; the
	// summed-up rows have no item of their own, so their folder is opened.
	args := []string{"-R", path}
	if t.K == "s" || t.K == "m" {
		args = []string{path}
	}
	if out, err := exec.Command("/usr/bin/open", args...).CombinedOutput(); err != nil {
		fail(w, http.StatusInternalServerError, strings.TrimSpace(string(out)))
		return
	}
	writeJSON(w, 200, map[string]string{"path": displayPath(path)})
}

func (a *app) handlePath(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	q := r.URL.Query()
	if !sameScan(w, q.Get("gen"), gen) {
		return
	}
	i, _ := strconv.Atoi(q.Get("i"))
	x, _ := strconv.Atoi(q.Get("x"))
	path, err := s.target(targetJSON{K: q.Get("k"), I: i, X: x})
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"path": displayPath(path)})
}

func (a *app) handleScan(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	var req struct {
		Path      string `json:"path"`
		WholeDisk bool   `json:"wholeDisk"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	path := strings.TrimSpace(req.Path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		path = filepath.Join(a.home, path[1:])
	}
	if path == "" && !req.WholeDisk {
		fail(w, http.StatusBadRequest, "Type the folder to scan.")
		return
	}
	if err := a.startScan(path, req.WholeDisk); err != nil {
		msg := err.Error()
		if errors.Is(err, os.ErrNotExist) {
			msg = "There is no folder at " + path
		}
		fail(w, http.StatusBadRequest, msg)
		return
	}
	s, gen = a.current()
	writeJSON(w, 200, a.status(s, gen))
}

// appName is how a running copy answers /api/hello.
const appName = "storage-analyzer"

func (a *app) handleHello(w http.ResponseWriter, r *http.Request) {
	if !a.hosts[r.Host] {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, 200, map[string]string{"app": appName})
}

// portTries is how many ports, counting up from the chosen one, are tried
// when it is taken.
const portTries = 20

// runningCopy returns the page address of a copy of this program already
// serving on port or one of the ports after it, or "".
func runningCopy(port int) string {
	client := http.Client{Timeout: 500 * time.Millisecond}
	for p := port; p < port+portTries; p++ {
		url := "http://127.0.0.1:" + strconv.Itoa(p) + "/"
		res, err := client.Get(url + "api/hello")
		if err != nil {
			continue
		}
		var hello struct {
			App string `json:"app"`
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&hello)
		res.Body.Close()
		if err == nil && hello.App == appName {
			return url
		}
	}
	return ""
}

// handleAlive is a page reporting that it is still open.
func (a *app) handleAlive(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	var req struct {
		Page string `json:"page"`
	}
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req)
	if req.Page != "" && len(req.Page) <= 64 {
		a.pageMu.Lock()
		a.pages[req.Page] = time.Now()
		a.pageMu.Unlock()
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleBye is a page saying it is being closed. Browsers send it as a
// beacon, which cannot carry headers, so the token comes in the body.
func (a *app) handleBye(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
		Page  string `json:"page"`
	}
	if !a.hosts[r.Host] || r.Method != "POST" ||
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req) != nil || req.Token != a.token {
		fail(w, http.StatusForbidden, "not allowed")
		return
	}
	a.pageMu.Lock()
	delete(a.pages, req.Page)
	a.pageMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) handleQuit(w http.ResponseWriter, r *http.Request, s *Scan, gen int) {
	writeJSON(w, 200, map[string]bool{"ok": true})
	go func() {
		time.Sleep(300 * time.Millisecond) // let the answer reach the page
		os.Exit(0)
	}()
}

// watch ends the program once no page has been open for a minute: started
// by double-click there is no terminal to stop it from, and it would
// otherwise stay in memory for good. A page that went silent without saying
// goodbye (a crashed or discarded tab) counts as closed after half an hour.
func (a *app) watch() {
	idleSince := time.Now()
	for now := range time.Tick(5 * time.Second) {
		a.pageMu.Lock()
		for id, seen := range a.pages {
			if now.Sub(seen) > 30*time.Minute {
				delete(a.pages, id)
			}
		}
		open := len(a.pages)
		a.pageMu.Unlock()
		if open > 0 {
			idleSince = now
		} else if now.Sub(idleSince) > time.Minute {
			os.Exit(0)
		}
	}
}

// serve scans and serves the page until the program is stopped. asApp is the
// double-clicked form: one copy at a time, which ends when its page is closed.
func serve(path string, wholeDisk bool, port int, open, asApp bool) error {
	home, _ := os.UserHomeDir()
	a := &app{home: home, hosts: map[string]bool{}, pages: map[string]time.Time{}}

	if asApp {
		if url := runningCopy(port); url != "" {
			// Already running: show its page instead of starting a second copy.
			if open {
				return exec.Command("/usr/bin/open", url).Run()
			}
			return nil
		}
	}

	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return err
	}
	a.token = hex.EncodeToString(tok)

	if err := a.startScan(path, wholeDisk); err != nil {
		return err
	}

	// Local only: the page is never reachable from another machine.
	var ln net.Listener
	var err error
	for p := port; p < port+portTries; p++ {
		ln, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err == nil {
			port = p
			break
		}
	}
	if err != nil {
		return err
	}
	a.hosts["127.0.0.1:"+strconv.Itoa(port)] = true
	a.hosts["localhost:"+strconv.Itoa(port)] = true

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !a.hosts[r.Host] || r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		// The page comes with its first screen of data, so it shows
		// something at once instead of after a round trip.
		s, gen := a.current()
		v, _ := a.view(s, gen, int(s.Root.id), 0)
		boot, _ := json.Marshal(v) // escapes <, > and &: safe inside a script element
		page := strings.Replace(indexHTML, "__TOKEN__", a.token, 1)
		page = strings.Replace(page, "__BOOT__", string(boot), 1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, page)
	})
	mux.HandleFunc("/api/status", a.guard("GET", a.handleStatus))
	mux.HandleFunc("/api/view", a.guard("GET", a.handleView))
	mux.HandleFunc("/api/top", a.guard("GET", a.handleTop))
	mux.HandleFunc("/api/errors", a.guard("GET", a.handleErrors))
	mux.HandleFunc("/api/path", a.guard("GET", a.handlePath))
	mux.HandleFunc("/api/reveal", a.guard("POST", a.handleReveal))
	mux.HandleFunc("/api/scan", a.guard("POST", a.handleScan))
	mux.HandleFunc("/api/alive", a.guard("POST", a.handleAlive))
	mux.HandleFunc("/api/quit", a.guard("POST", a.handleQuit))
	mux.HandleFunc("/api/bye", a.handleBye)
	mux.HandleFunc("/api/hello", a.handleHello)

	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	fmt.Printf("Storage Analyzer is running at %s\nPress Ctrl+C to stop.\n", url)
	if open {
		exec.Command("/usr/bin/open", url).Start()
	}
	if asApp {
		go a.watch()
	}
	return http.Serve(ln, mux)
}
