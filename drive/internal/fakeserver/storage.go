// Package fakeserver is a small Procy server for tests, written from the contract: a storage in memory, the requests of
// a drive, and places where a test can break something.
package fakeserver

import (
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// Entry is a file or folder as the server sends it.
type Entry struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	MTime    int64  `json:"mtime"`
	Dir      bool   `json:"dir"`
	ReadOnly bool   `json:"read_only"`
}

// Expect is what a request says a file has to be.
type Expect struct {
	Absent bool  `json:"absent"`
	Size   int64 `json:"size"`
	MTime  int64 `json:"mtime"`
}

// Failure is an answer with an error.
type Failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (f *Failure) Error() string { return f.Code }

func fail(code string) error { return &Failure{Code: code, Message: "fake: " + code} }

type node struct {
	dir      bool
	data     []byte
	mtime    int64
	readOnly bool
}

// Storage is the device's files. It is safe for concurrent use.
type Storage struct {
	FoldCase  bool          // names that differ only in case are the same, as on Windows
	Precision time.Duration // of modification times; 0 is a nanosecond

	mu    sync.Mutex
	files map[string]*node
	clock int64
}

// NewStorage returns one that is empty.
func NewStorage() *Storage {
	return &Storage{files: map[string]*node{"": {dir: true}}, clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()}
}

func (s *Storage) round(t int64) int64 {
	if s.Precision > 1 {
		return t - t%int64(s.Precision)
	}
	return t
}

// key returns the name under which a file is kept.
func (s *Storage) key(name string) string {
	if !s.FoldCase || s.files[name] != nil {
		return name
	}
	for k := range s.files {
		if strings.EqualFold(k, name) {
			return k
		}
	}
	// The folders may be written differently.
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return s.key(name[:i]) + name[i:]
	}
	return name
}

func parent(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[:i]
	}
	return ""
}

func entry(name string, n *node) Entry {
	e := Entry{Name: path.Base("/" + name), Size: int64(len(n.data)), MTime: n.mtime, Dir: n.dir, ReadOnly: n.readOnly}
	if name == "" {
		e.Name = ""
	}
	return e
}

// Write changes a file as somebody on the device would, and returns it. Folders are made as needed.
func (s *Storage) Write(name, data string) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock += int64(2 * time.Second)
	return s.put(name, []byte(data), s.round(s.clock))
}

// WriteAt is Write with a modification time.
func (s *Storage) WriteAt(name, data string, mtime int64) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.put(name, []byte(data), mtime)
}

func (s *Storage) put(name string, data []byte, mtime int64) Entry {
	for d := parent(name); s.files[d] == nil; d = parent(d) {
		s.files[d] = &node{dir: true, mtime: s.clock}
	}
	name = s.key(name)
	n := &node{data: data, mtime: mtime}
	s.files[name] = n
	return entry(name, n)
}

// Mkdir makes a folder.
func (s *Storage) Mkdir(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[name] = &node{dir: true, mtime: s.clock}
}

// Delete removes a file or a folder with all in it.
func (s *Storage) Delete(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.files {
		if k != "" && (k == name || strings.HasPrefix(k, name+"/")) {
			delete(s.files, k)
		}
	}
}

// Read returns a file's contents, and whether it is there.
func (s *Storage) Read(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.files[s.key(name)]
	if n == nil || n.dir {
		return "", false
	}
	return string(n.data), true
}

// Names returns the paths of all files, sorted.
func (s *Storage) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []string
	for k, n := range s.files {
		if !n.dir {
			all = append(all, k)
		}
	}
	slices.Sort(all)
	return all
}

func (s *Storage) stat(name string) (Entry, error) {
	k := s.key(name)
	n := s.files[k]
	if n == nil {
		return Entry{}, fail("not_found")
	}
	return entry(k, n), nil
}

func (s *Storage) met(name string, x *Expect) error {
	n := s.files[s.key(name)]
	switch {
	case x == nil:
	case x.Absent && n != nil, !x.Absent && (n == nil || int64(len(n.data)) != x.Size || n.mtime != x.MTime):
		return fail("changed")
	}
	return nil
}

func (s *Storage) list(name string) ([]Entry, error) {
	k := s.key(name)
	n := s.files[k]
	if n == nil {
		return nil, fail("not_found")
	}
	if !n.dir {
		return nil, fail("not_dir")
	}
	var all []Entry
	for f, n := range s.files {
		if f != "" && parent(f) == k {
			all = append(all, entry(f, n))
		}
	}
	slices.SortFunc(all, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
}

func (s *Storage) commit(r *Request, data []byte) (Entry, error) {
	if p := s.files[s.key(parent(r.Path))]; p == nil || !p.dir {
		return Entry{}, fail("not_found")
	}
	if n := s.files[s.key(r.Path)]; n != nil && n.dir {
		return Entry{}, fail("is_dir")
	} else if n != nil && n.readOnly {
		return Entry{}, fail("denied")
	}
	if err := s.met(r.Path, r.Expect); err != nil {
		return Entry{}, err
	}
	t := r.MTime
	if t == 0 {
		s.clock += int64(time.Second)
		t = s.clock
	}
	return s.put(r.Path, data, s.round(t)), nil
}

func (s *Storage) small(r *Request) (*Entry, error) {
	switch r.Op {
	case "stat":
	case "set_time":
		n := s.files[s.key(r.Path)]
		if n == nil {
			return nil, fail("not_found")
		}
		if err := s.met(r.Path, r.Expect); err != nil {
			return nil, err
		}
		n.mtime = s.round(r.MTime)
	case "mkdir":
		if s.files[s.key(r.Path)] != nil {
			return nil, fail("exists")
		}
		if p := s.files[s.key(parent(r.Path))]; p == nil {
			return nil, fail("not_found")
		}
		s.files[s.key(r.Path)] = &node{dir: true, mtime: s.clock}
		return nil, nil
	case "remove", "rmdir":
		k := s.key(r.Path)
		n := s.files[k]
		switch {
		case n == nil:
			return nil, fail("not_found")
		case n.dir != (r.Op == "rmdir") && n.dir:
			return nil, fail("is_dir")
		case n.dir != (r.Op == "rmdir"):
			return nil, fail("not_dir")
		}
		if err := s.met(r.Path, r.Expect); err != nil {
			return nil, err
		}
		for f := range s.files {
			if strings.HasPrefix(f, k+"/") {
				return nil, fail("not_empty")
			}
		}
		delete(s.files, k)
		return nil, nil
	case "rename":
		from, to := s.key(r.Path), s.key(r.To)
		if s.files[from] == nil {
			return nil, fail("not_found")
		}
		if p := s.files[s.key(parent(r.To))]; p == nil {
			return nil, fail("not_found")
		}
		if err := s.met(r.To, r.Expect); err != nil {
			return nil, err
		}
		if n := s.files[to]; n != nil && to != from {
			if !r.Replace {
				return nil, fail("exists")
			}
			if n.dir {
				return nil, fail("is_dir")
			}
		}
		moved := map[string]*node{}
		for f, n := range s.files {
			if f == from || strings.HasPrefix(f, from+"/") {
				moved[f] = n
				delete(s.files, f)
			}
		}
		delete(s.files, to)
		for f, n := range moved {
			s.files[r.To+f[len(from):]] = n
		}
		e, err := s.stat(r.To)
		return &e, err
	default:
		return nil, fail("unsupported")
	}
	e, err := s.stat(r.Path)
	return &e, err
}
