package main

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Flags on a Dir.
const (
	flagUnreadable  uint8 = 1 << iota // the folder could not be listed (permissions)
	flagOtherVolume                   // mount point of another volume; not descended into
	flagDataless                      // cloud-only folder: its contents are not on this disk
	flagVolume                        // a whole volume (whole-disk scans)
	flagPartial                       // some entries inside could not be read
	flagOpaque                        // shown as one block with a known size; nothing inside to list
)

// Files at least this big are kept individually; smaller ones are summed per folder.
const bigFile = 256 << 10

// SF_DATALESS from <sys/stat.h>: the item's content lives in the cloud, not on disk.
const sfDataless = 0x40000000

const dataVolume = "/System/Volumes/Data"

// scanWorkers is the number of folders read in parallel (0 = pick automatically).
var scanWorkers int

type File struct {
	name string
	size int64
}

// Dir is one folder. The tree is readable while the scan is still running:
// the totals are atomic and grow as the folders below are read, and the
// structure fields are written once, under Scan.tree, when the folder is read.
type Dir struct {
	name   string
	parent *Dir

	// Written once under Scan.tree.
	dirs       []*Dir
	files      []File // files >= bigFile
	smallSize  int64  // sum of the files < bigFile directly in this folder
	smallCount int64
	id         int32
	flags      uint8

	size    atomic.Int64 // bytes inside, recursively, found so far
	count   atomic.Int64 // files inside, recursively, found so far
	shared  atomic.Int64 // bytes of copies inside whose space is counted at another copy
	pending atomic.Int32 // folders inside (itself included) not read yet; 0 = complete
}

type DiskInfo struct {
	Total int64 `json:"total"`
	Free  int64 `json:"free"`
}

type work struct {
	d    *Dir
	path string
	dev  int32
}

type devIno struct {
	dev int32
	ino uint64
}

// Scan is a scan, running or finished.
type Scan struct {
	Root      *Dir
	Path      string // the scanned folder ("" for a whole-disk scan)
	WholeDisk bool
	Started   time.Time
	Disk      DiskInfo

	tree  sync.RWMutex // guards the structure fields of every Dir, and index
	index []*Dir       // id -> Dir
	roots map[*Dir]string
	notes map[*Dir]string // what the blocks that cannot be opened are
	scan  *Dir            // the folder that is read; Root, or the Data volume under it
	start string          // its path

	// Work queue, first in first out: folders are read level by level, so
	// the top of the tree is known almost at once.
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []work
	head    int
	pending int // folders queued or being read

	// A file with several hard links, or with copy-on-write copies (clones),
	// takes its space once. It is charged to the first of them the scan meets.
	links   idSet
	clones  idSet
	noClone atomic.Bool // the file system has no clone information

	errMu    sync.Mutex
	errPaths []string

	nDirs, nErrs atomic.Int64
	current      atomic.Pointer[string]
	cancelled    atomic.Bool
	done         atomic.Bool
	duration     atomic.Int64 // nanoseconds, set when done
}

// newScan prepares the scan of one folder.
func newScan(path string) *Scan {
	s := &Scan{
		Path:    path,
		Started: time.Now(),
		roots:   make(map[*Dir]string),
		start:   path,
	}
	s.cond = sync.NewCond(&s.mu)
	name := filepath.Base(path)
	s.Root = s.addRoot(nil, name, path, 0)
	s.Root.pending.Store(1)
	s.scan = s.Root
	s.Disk = diskInfo(path)
	return s
}

// newDiskScan prepares the scan of the whole startup disk: the Data volume,
// which holds everything a user can change, is read folder by folder; the
// volumes macOS manages itself (the sealed system, swap, startup files)
// appear next to it as single blocks of their real size.
func newDiskScan() *Scan {
	s := &Scan{
		WholeDisk: true,
		Started:   time.Now(),
		roots:     make(map[*Dir]string),
		notes:     make(map[*Dir]string),
		start:     dataVolume,
	}
	s.cond = sync.NewCond(&s.mu)
	s.Root = s.addRoot(nil, "This Mac", "", flagVolume)
	s.Root.pending.Store(1)
	s.scan = s.addRoot(s.Root, "Data (your files and apps)", dataVolume, flagVolume)
	s.scan.pending.Store(1)
	s.Disk = diskInfo(dataVolume)
	rest := s.Disk.Total - s.Disk.Free - volumeUsed(dataVolume)
	for _, v := range systemVolumes() {
		s.addBlock(s.Root, v.name, v.path, flagVolume, v.used,
			"A volume that macOS manages itself. Nothing in it can be removed by hand, so it is shown as one block of its real size.")
		rest -= v.used
	}
	if rest > 0 {
		s.addBlock(s.Root, "Recovery and disk overhead", "", 0, rest,
			"What the disk uses beyond its mounted volumes: the recovery system and the disk's own bookkeeping.")
	}
	return s
}

func (s *Scan) addRoot(parent *Dir, name, path string, flags uint8) *Dir {
	d := &Dir{name: name, parent: parent, flags: flags, id: int32(len(s.index))}
	s.index = append(s.index, d)
	if parent != nil {
		parent.dirs = append(parent.dirs, d)
	}
	if path != "" {
		s.roots[d] = path
	}
	return d
}

// addBlock adds something of a known size that has nothing inside to list.
func (s *Scan) addBlock(parent *Dir, name, path string, flags uint8, size int64, note string) {
	d := s.addRoot(parent, name, path, flags|flagOpaque)
	s.notes[d] = note
	for a := d; a != nil; a = a.parent {
		a.size.Add(size)
	}
}

// run reads everything and returns when the scan is finished or cancelled.
func (s *Scan) run() {
	workers := scanWorkers
	if workers <= 0 {
		// Reading is mostly waiting on the file system, so more readers
		// than cores still helps; past 32 it no longer does.
		workers = 2 * runtime.NumCPU()
		if workers > 32 {
			workers = 32
		}
	}

	var st syscall.Stat_t
	if err := syscall.Stat(s.start, &st); err != nil {
		s.noteError(s.start)
		s.finishDir(s.scan, flagUnreadable, 0, 0, 0, 0)
	} else {
		s.queue = append(s.queue, work{s.scan, s.start, st.Dev})
		s.pending = 1
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := &reader{s: s, buf: make([]byte, 256<<10)}
				r.loop()
			}()
		}
		wg.Wait()
	}

	if s.WholeDisk {
		if !s.cancelled.Load() {
			s.addUnseen()
		}
		s.Root.pending.Store(0)
	}
	s.Disk = diskInfo(s.start)
	s.duration.Store(int64(time.Since(s.Started)))
	s.done.Store(true)
}

// addUnseen closes the gap between what the Data volume really uses and the
// files the scan could read: local snapshots, folders macOS did not allow
// reading and the file system's own bookkeeping. With it the whole-disk total
// equals the disk's used space.
func (s *Scan) addUnseen() {
	gap := volumeUsed(dataVolume) - s.scan.size.Load()
	if gap <= 0 {
		return
	}
	s.tree.Lock()
	s.addBlock(s.scan, "Not visible to the scan", "", 0, gap,
		"Space this volume uses that is not in any file the scan could read: local Time Machine snapshots, folders macOS did not allow reading, and the file system's own bookkeeping.")
	s.tree.Unlock()
}

func (s *Scan) cancel() { s.cancelled.Store(true); s.cond.Broadcast() }

func (s *Scan) noteError(path string) {
	s.nErrs.Add(1)
	s.errMu.Lock()
	if len(s.errPaths) < 500 {
		s.errPaths = append(s.errPaths, path)
	}
	s.errMu.Unlock()
}

// idSet is a set of file ids that many readers add to at once; it is split
// in parts so that they rarely wait for each other.
type idSet struct {
	parts [64]struct {
		mu sync.Mutex
		m  map[devIno]struct{}
		_  [48]byte // keep the parts on separate cache lines
	}
}

// claim adds key and reports whether it was new.
func (set *idSet) claim(key devIno) bool {
	p := &set.parts[(key.ino*0x9E3779B97F4A7C15)>>58]
	p.mu.Lock()
	if p.m == nil {
		p.m = make(map[devIno]struct{})
	}
	_, seen := p.m[key]
	if !seen {
		p.m[key] = struct{}{}
	}
	p.mu.Unlock()
	return !seen
}

// finishDir records that d has been read: it adds what was found directly in
// it to d and every folder above, and updates their count of unread folders.
func (s *Scan) finishDir(d *Dir, flags uint8, bytes, files, shared int64, queued int) {
	if flags != 0 {
		s.tree.Lock()
		d.flags |= flags
		s.tree.Unlock()
	}
	delta := int32(queued) - 1
	for a := d; a != nil; a = a.parent {
		if bytes != 0 {
			a.size.Add(bytes)
		}
		if files != 0 {
			a.count.Add(files)
		}
		if shared != 0 {
			a.shared.Add(shared)
		}
		// In a whole-disk scan the top node stays unfinished until run
		// has taken its last step.
		if delta != 0 && !(s.WholeDisk && a == s.Root) {
			a.pending.Add(delta)
		}
	}
	s.nDirs.Add(1)
}

// reader is the state of one worker.
type reader struct {
	s    *Scan
	buf  []byte
	kids []work

	// The folder being read.
	w          work
	prefix     string
	dirs       []*Dir
	files      []File
	smallSize  int64
	smallCount int64
	bytes      int64
	count      int64
	shared     int64
	flags      uint8
}

func (r *reader) loop() {
	s := r.s
	for {
		s.mu.Lock()
		for s.head == len(s.queue) && s.pending > 0 && !s.cancelled.Load() {
			s.cond.Wait()
		}
		if s.head == len(s.queue) || s.cancelled.Load() {
			s.mu.Unlock()
			return
		}
		w := s.queue[s.head]
		s.queue[s.head] = work{}
		s.head++
		if s.head >= 4096 && s.head*2 >= len(s.queue) {
			n := copy(s.queue, s.queue[s.head:])
			clear(s.queue[n:])
			s.queue = s.queue[:n]
			s.head = 0
		}
		s.mu.Unlock()

		r.read(w)

		s.mu.Lock()
		s.queue = append(s.queue, r.kids...)
		s.pending += len(r.kids) - 1
		if s.pending == 0 || len(r.kids) > 1 {
			s.cond.Broadcast()
		} else if len(r.kids) == 1 {
			s.cond.Signal()
		}
		s.mu.Unlock()
	}
}

// read reads one folder: it sums its files, publishes its children and leaves
// the subfolders still to read in r.kids.
func (r *reader) read(w work) {
	s, d := r.s, w.d
	r.w = w
	r.kids = r.kids[:0]
	r.dirs, r.files = nil, nil
	r.smallSize, r.smallCount, r.bytes, r.count, r.shared, r.flags = 0, 0, 0, 0, 0, 0
	r.prefix = w.path
	if !strings.HasSuffix(r.prefix, "/") {
		r.prefix += "/"
	}
	s.current.Store(&w.path)

	fd, err := syscall.Open(w.path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		s.noteError(w.path)
		s.finishDir(d, flagUnreadable, 0, 0, 0, 0)
		return
	}
	// A folder that another volume is mounted on lists as an ordinary folder
	// in its parent; only once opened does it show that volume's device.
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err == nil && st.Dev != w.dev {
		syscall.Close(fd)
		s.finishDir(d, flagOtherVolume, 0, 0, 0, 0)
		return
	}

	seen := false
	each := func(e *entry) {
		seen = true
		switch {
		case e.err != 0:
			r.flags |= flagPartial
		case e.isDir:
			r.addDir(string(e.name), e.flags)
		default:
			r.addFile(e, "")
		}
	}
	unsupported := func(err error) bool {
		return !seen && (err == syscall.ENOTSUP || err == syscall.EINVAL)
	}
	clones := !s.noClone.Load()
	err = bulkRead(fd, r.buf, clones, each)
	if clones && unsupported(err) {
		s.noClone.Store(true)
		err = bulkRead(fd, r.buf, false, each)
	}
	syscall.Close(fd)
	if err != nil {
		if unsupported(err) {
			r.readSlow() // a file system without bulk reads
		} else {
			if seen {
				r.flags |= flagPartial
			} else {
				r.flags |= flagUnreadable
			}
			s.noteError(w.path)
		}
	}

	s.tree.Lock()
	for _, c := range r.dirs {
		c.id = int32(len(s.index))
		s.index = append(s.index, c)
	}
	d.dirs, d.files = r.dirs, r.files
	d.smallSize, d.smallCount = r.smallSize, r.smallCount
	s.tree.Unlock()

	s.finishDir(d, r.flags, r.bytes, r.count, r.shared, len(r.kids))
}

// readSlow is the portable way to read a folder: list it, then lstat each entry.
func (r *reader) readSlow() {
	f, err := os.Open(r.w.path)
	if err != nil {
		r.flags |= flagUnreadable
		r.s.noteError(r.w.path)
		return
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		if len(entries) == 0 {
			r.flags |= flagUnreadable
		} else {
			r.flags |= flagPartial
		}
		r.s.noteError(r.w.path)
	}
	var st syscall.Stat_t
	for _, e := range entries {
		name := e.Name()
		if err := syscall.Lstat(r.prefix+name, &st); err != nil {
			r.flags |= flagPartial
			continue
		}
		if st.Mode&syscall.S_IFMT == syscall.S_IFDIR {
			r.addDir(name, st.Flags)
		} else {
			r.addFile(&entry{ino: st.Ino, nlink: uint32(st.Nlink), alloc: st.Blocks * 512}, name)
		}
	}
}

func (r *reader) addDir(name string, bsdFlags uint32) {
	child := &Dir{name: name, parent: r.w.d}
	r.dirs = append(r.dirs, child)
	if bsdFlags&sfDataless != 0 {
		child.flags = flagDataless
		return
	}
	child.pending.Store(1)
	r.kids = append(r.kids, work{child, r.prefix + name, r.w.dev})
}

// addFile counts one file. Its name is e.name, or name when the caller has
// it as a string already.
func (r *reader) addFile(e *entry, name string) {
	s := r.s
	size := e.alloc
	switch {
	case e.nlink > 1 && e.alloc > 0 && !s.links.claim(devIno{r.w.dev, e.ino}):
		// Another name of a file already counted.
		size = 0
	case e.cloneRefs > 1 && !s.clones.claim(devIno{r.w.dev, e.cloneID}):
		// An identical copy-on-write copy of a file already counted: the
		// two share every block. (A copy changed since then has its own id
		// and is counted in full, shared part included: that can overstate
		// it, but never hides a large file.)
		size = 0
	}

	r.count++
	r.bytes += size
	r.shared += e.alloc - size
	if size >= bigFile {
		if name == "" {
			name = string(e.name)
		}
		r.files = append(r.files, File{name, size})
	} else {
		r.smallSize += size
		r.smallCount++
	}
}

// pathOf returns the real path of a folder, or "" when it has none.
func (s *Scan) pathOf(d *Dir) string {
	var parts []string
	for ; d != nil; d = d.parent {
		if p, ok := s.roots[d]; ok {
			parts = append(parts, p)
			for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
				parts[i], parts[j] = parts[j], parts[i]
			}
			return filepath.Join(parts...)
		}
		if d.flags&flagOpaque != 0 || d.parent == nil {
			return ""
		}
		parts = append(parts, d.name)
	}
	return ""
}

// displayPath is a real path without the Data volume prefix, which is how
// the same folder appears in Finder (/Users/..., /Applications/...).
func displayPath(p string) string {
	if p == dataVolume {
		return "/"
	}
	if strings.HasPrefix(p, dataVolume+"/") {
		return p[len(dataVolume):]
	}
	return p
}

func diskInfo(path string) DiskInfo {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return DiskInfo{}
	}
	return DiskInfo{
		Total: int64(fs.Blocks) * int64(fs.Bsize),
		Free:  int64(fs.Bavail) * int64(fs.Bsize),
	}
}

func cstr(b []int8) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c == 0 {
			break
		}
		out = append(out, byte(c))
	}
	return string(out)
}

type volume struct {
	name, path string
	used       int64
}

var diskRe = regexp.MustCompile(`^/dev/(disk\d+)(s\d+)`)

// systemVolumes lists the mounted volumes that share the startup disk's
// space with the Data volume: the sealed system, swap, startup files.
func systemVolumes() []volume {
	n, err := syscall.Getfsstat(nil, 2 /* MNT_NOWAIT */)
	if err != nil || n == 0 {
		return nil
	}
	mounts := make([]syscall.Statfs_t, n)
	if n, err = syscall.Getfsstat(mounts, 2); err != nil {
		return nil
	}
	mounts = mounts[:n]

	var disk string
	for _, m := range mounts {
		if cstr(m.Mntonname[:]) == "/" {
			if g := diskRe.FindStringSubmatch(cstr(m.Mntfromname[:])); g != nil {
				disk = g[1]
			}
		}
	}
	names := map[string]string{
		"/":                       "macOS system (read-only)",
		"/System/Volumes/VM":      "Swap and sleep image",
		"/System/Volumes/Preboot": "Startup files (Preboot)",
		"/System/Volumes/Update":  "macOS update files",
	}
	var out []volume
	seen := map[string]bool{}
	for _, m := range mounts {
		g := diskRe.FindStringSubmatch(cstr(m.Mntfromname[:]))
		on := cstr(m.Mntonname[:])
		if g == nil || g[1] != disk || on == dataVolume || seen[g[2]] {
			continue
		}
		seen[g[2]] = true // one mount per volume (the system volume can be mounted twice)
		name := names[on]
		if name == "" {
			name = filepath.Base(on) + " volume"
		}
		out = append(out, volume{name, on, volumeUsed(on)})
	}
	return out
}
