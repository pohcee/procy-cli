package cache

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/program"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// A program that saves a file replaces what is on the device. Nobody is told when that is all right: when the program has
// seen what it replaces. So it is noted which version each program has read. If one saves that has seen an older version
// only, or if one saves that has read nothing and any other has seen an older version, its file becomes a conflict copy.
// These notes are kept on the disk and never get too old: forgetting one would mean to overwrite something silently.

// sight is a version of a file that a program has read.
type sight struct {
	Version
	By   string `json:"by,omitempty"` // the program; "" if it isn't known, or ended before the drive was mapped
	open int    // how many handles it read this with are still open
}

// never is what somebody has seen who wrote a file that shouldn't have been there.
var never = Version{Size: -1}

// seen is what is known about the versions of one file.
type seen struct {
	Sights []*sight `json:"sights,omitempty"`
	// Copy is where our changes went after a conflict, so that the next save goes there too, and CopyIs what it was then.
	Copy   string   `json:"copy,omitempty"`
	CopyIs *Version `json:"copy_is,omitempty"`
	// CopyGone: somebody deleted or renamed the copy, so the person has dealt with the conflict.
	CopyGone bool `json:"copy_gone,omitempty"`
	// Gone is the version that we took away from this name, by a rename or a deletion. The file of ours that comes next
	// replaces it. It is forgotten once anything else is seen there.
	Gone *Version `json:"gone,omitempty"`
	// Left is what a save that wasn't confirmed may have left here. Who has seen never knows that too.
	Left *Version `json:"left,omitempty"`
}

// missed returns the version that a save of the programs by is based on, if somebody else has made now of it without them
// knowing. Nil: they may replace now.
func (s *seen) missed(now Version, by ...string) *Version {
	if s.Gone != nil && *s.Gone == now {
		return nil
	}
	if s.Left != nil && *s.Left == now {
		return s.missedBut(never, now, by...)
	}
	return s.missedBut(now, now, by...)
}

func (s *seen) missedBut(also, now Version, by ...string) *Version {
	knows := false
	for _, x := range s.Sights {
		if x.By != "" && slices.Contains(by, x.By) {
			if x.Version != now && x.Version != also {
				return &x.Version
			}
			knows = true
		}
	}
	if knows {
		return nil
	}
	for _, x := range s.Sights {
		if x.Version != now && x.Version != also {
			return &x.Version
		}
	}
	return nil
}

func (s *seen) add(v Version, by string) *sight {
	for _, x := range s.Sights {
		if x.Version == v && x.By == by {
			return x
		}
	}
	x := &sight{Version: v, By: by}
	s.Sights = append(s.Sights, x)
	return x
}

// forget drops what a program has seen before. While it has the older version open too, nobody can tell which one it
// will save.
func (s *seen) forget(by string, but Version) {
	if by != "" {
		s.Sights = slices.DeleteFunc(s.Sights, func(x *sight) bool { return x.By == by && x.Version != but && x.open == 0 })
	}
}

// turned says that we made v of the version was.
func (s *seen) turned(was *Version, v Version) {
	if was == nil {
		return
	}
	for _, x := range s.Sights {
		if x.Version == *was {
			x.Version = v
		}
	}
}

// tidy drops what is there twice.
func (s *seen) tidy() {
	kept := s.Sights[:0]
	for i, x := range s.Sights {
		again := func(y *sight) bool { return y.Version == x.Version && y.By == x.By }
		if x.open > 0 || !slices.ContainsFunc(kept, again) && !slices.ContainsFunc(s.Sights[i+1:], func(y *sight) bool { return y.open > 0 && again(y) }) {
			kept = append(kept, x)
		}
	}
	clear(s.Sights[len(kept):])
	s.Sights = kept
}

func clones(all []*sight) []*sight {
	c := make([]*sight, 0, len(all))
	for _, x := range all {
		c = append(c, &sight{Version: x.Version, By: x.By})
	}
	return c
}

// The methods below are called with the lock of the cache.

func (c *Cache) seenOf(name string) *seen {
	s := c.seen[c.key(name)]
	if s == nil {
		s = &seen{}
		c.seen[c.key(name)] = s
	}
	return s
}

func (c *Cache) saw(name string, v Version, by string) *sight {
	s := c.seenOf(name)
	n := len(s.Sights)
	if s.Gone != nil {
		s.Gone = nil
		c.seenChanged(name)
	}
	s.forget(by, v)
	x := s.add(v, by)
	if len(s.Sights) != n || x.open == 0 {
		c.seenChanged(name)
	}
	return x
}

// basis is what a save is based on that mustn't replace what is on the device.
type basis struct {
	version *Version
	saveAs  string
}

// basisOf returns nil if the programs by may replace now.
func (c *Cache) basisOf(name string, now Version, by ...string) *basis {
	s := c.seen[c.key(name)]
	if s == nil {
		return nil
	}
	if s.CopyGone {
		delete(c.copies, c.key(s.Copy))
		s.Copy, s.CopyIs, s.CopyGone = "", nil, false
		s.Sights = slices.DeleteFunc(s.Sights, func(x *sight) bool { return x.open == 0 && !program.Alive(x.By) })
		c.seenChanged(name)
	}
	v := s.missed(now, by...)
	switch {
	case v == nil:
		return nil
	case s.Copy != "":
		return &basis{s.CopyIs, s.Copy}
	}
	was := *v
	return &basis{version: &was}
}

// seenSaved notes that a file with changes of the programs by was saved as v. over is what it replaced; nil is nothing.
func (c *Cache) seenSaved(name string, over *Version, v Version, by ...string) {
	s := c.seenOf(name)
	s.replaced(over, v)
	for _, p := range by {
		s.forget(p, v)
		s.add(v, p)
	}
	s.tidy()
	if of, ok := c.copies[c.key(name)]; ok { // somebody works on the copy
		if x := c.seen[of]; x != nil && x.CopyGone {
			x.CopyGone = false
			c.seenChanged(of)
		}
	}
	c.seenChanged(name)
}

// replaced notes that v of ours has taken the place of was; nil is nothing.
func (s *seen) replaced(was *Version, v Version) {
	switch {
	case was != nil:
		s.turned(was, v) // if it isn't Gone, somebody else has made it since, and who knows only Gone doesn't know it
	case s.Gone != nil:
		s.turned(s.Gone, v)
	default:
		s.Sights = nil
	}
	s.Gone = nil
}

// seenUnsaved notes that the programs by had a file of ours under a name, for which the device hasn't confirmed one. If it
// has another one there than was sent, that is somebody else's.
func (c *Cache) seenUnsaved(name string, i *info, by ...string) {
	s := c.seenOf(name)
	if n := len(i.Sent); n > 0 {
		s.Left = &i.Sent[n-1].Version
	}
	s.addNever(by)
	c.seenChanged(name)
}

func (s *seen) addNever(by []string) {
	for _, p := range by {
		if !slices.ContainsFunc(s.Sights, func(x *sight) bool { return x.By == p }) {
			s.add(never, p)
		}
	}
}

// seenCopied notes that what the programs by saved of a file went to a copy.
func (c *Cache) seenCopied(name, to string, v Version, by ...string) {
	s := c.seenOf(name)
	s.addNever(by)
	if s.Copy != "" {
		delete(c.copies, c.key(s.Copy))
	}
	s.Copy, s.CopyIs, s.CopyGone = to, &v, false
	s.Gone = nil // what comes next doesn't replace it, as somebody else's file is there
	c.copies[c.key(to)] = c.key(name)
	c.seenChanged(name)
}

func (c *Cache) copyTaken(name string) {
	if of, ok := c.copies[c.key(name)]; ok {
		if s := c.seen[of]; s != nil {
			s.CopyGone = true
			c.seenChanged(of)
		}
	}
}

// seenRemoved notes that we deleted a file that was v.
func (c *Cache) seenRemoved(name string, v *Version) {
	c.copyTaken(name)
	if s := c.seen[c.key(name)]; s != nil && v != nil {
		s.Gone = v
		c.seenChanged(name)
	}
}

// seenRenamed notes that the device has given a file, now v, another name, and what it had under that before.
func (c *Cache) seenRenamed(from, to string, v Version, replaced *Version) {
	if c.key(from) == c.key(to) {
		return
	}
	c.copyTaken(from)
	f, t := c.seen[c.key(from)], c.seen[c.key(to)]
	if f == nil && t == nil {
		return
	}
	n := &seen{}
	if t != nil {
		n.Sights, n.Copy, n.CopyIs, n.CopyGone, n.Gone, n.Left = t.Sights, t.Copy, t.CopyIs, t.CopyGone, t.Gone, t.Left
		n.replaced(replaced, v)
	}
	if f != nil {
		rest := clones(f.Sights)
		for _, x := range f.Sights {
			n.forget(x.By, v)
		}
		n.Sights = append(n.Sights, f.Sights...) // those that the handles know
		n.tidy()
		f.Sights, f.Gone = rest, &v
		c.seenChanged(from)
	}
	c.seen[c.key(to)] = n
	if of, ok := c.copies[c.key(to)]; ok {
		if s := c.seen[of]; s != nil {
			s.CopyGone = false
			c.seenChanged(of)
		}
	}
	c.seenChanged(to)
}

// Parted says that what somebody else made of a file has another name now, so that under this one is only ours.
func (c *Cache) Parted(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.seen[c.key(name)]
	if s == nil {
		return
	}
	var now *Version
	if it := c.items[c.key(name)]; it != nil {
		it.mu.Lock()
		now = it.known()
		it.mu.Unlock()
	}
	s.Gone = nil
	s.Sights = slices.DeleteFunc(s.Sights, func(x *sight) bool { return x.open == 0 && (now == nil || x.Version != *now) })
	c.seenChanged(name)
}

func (c *Cache) seenRenamedDir(from, to string) {
	prefix := c.key(from) + "/"
	moved := func(k string) string { return c.key(to) + k[len(prefix)-1:] }
	for k, s := range c.seen {
		if s.Copy != "" && strings.HasPrefix(c.key(s.Copy), prefix) {
			s.Copy = to + s.Copy[len(from):]
			c.seenChanged(k)
		}
		if strings.HasPrefix(k, prefix) {
			delete(c.seen, k)
			c.seenChanged(k)
			c.seen[moved(k)] = s
			c.seenChanged(moved(k))
		}
	}
	c.copies = map[string]string{}
	for k, s := range c.seen {
		if s.Copy != "" {
			c.copies[c.key(s.Copy)] = k
		}
	}
}

// The file of the notes has a line for each change, of which the last one counts.

type seenLine struct {
	Name string `json:"name"`
	*seen
}

func (c *Cache) seenFile() string { return filepath.Join(c.o.Dir, "seen") }

func (c *Cache) seenChanged(name string) {
	k := c.key(name)
	c.unwritten[k] = struct{}{}
	if len(c.unwritten) == 1 {
		select {
		case c.write <- struct{}{}:
		default:
		}
	}
}

// writeSeen writes what changed since the last time. sync is for a power cut.
func (c *Cache) writeSeen(sync bool) error {
	c.seenMu.Lock()
	defer c.seenMu.Unlock()
	c.mu.Lock()
	var b []byte
	n := len(c.unwritten)
	whole := c.seenLog == nil || c.lines > 1000+4*len(c.seen)
	add := func(k string, s *seen) {
		line, _ := json.Marshal(seenLine{k, s})
		b = append(append(b, line...), '\n')
	}
	if whole {
		n = len(c.seen)
		for k, s := range c.seen {
			add(k, s)
		}
	} else {
		for k := range c.unwritten {
			s := c.seen[k]
			if s == nil {
				s = &seen{}
			}
			add(k, s)
		}
	}
	was := c.unwritten
	c.unwritten = map[string]struct{}{}
	c.mu.Unlock()
	err := c.appendSeen(b, whole, sync)
	if err != nil { // the next one writes all of them, as this one may have left half a line
		if c.seenLog != nil {
			_ = c.seenLog.Close()
			c.seenLog = nil
		}
		c.mu.Lock()
		for k := range was {
			c.unwritten[k] = struct{}{}
		}
		c.mu.Unlock()
		return err
	}
	if whole {
		c.lines = 0
	}
	c.lines += n
	return nil
}

func (c *Cache) appendSeen(b []byte, whole, sync bool) error {
	if !whole {
		_, err := c.seenLog.Write(b)
		if err == nil && sync {
			err = c.seenLog.Sync()
		}
		return err
	}
	if c.seenLog != nil {
		_ = c.seenLog.Close()
		c.seenLog = nil
	}
	tmp := c.seenFile() + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: our own folder
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = patiently(func() error { return replaceFile(tmp, c.seenFile(), true) })
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(c.o.Dir)
	c.seenLog, err = os.OpenFile(c.seenFile(), os.O_WRONLY|os.O_APPEND, 0o600)
	return err
}

func (c *Cache) loadSeen() error {
	f, err := os.Open(c.seenFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReader(f)
	for {
		b, err := r.ReadBytes('\n')
		if err != nil { // also half a line, after a crash
			break
		}
		l := seenLine{seen: &seen{}}
		if json.Unmarshal(b, &l) == nil && l.Name != "" {
			c.seen[l.Name] = l.seen
		}
	}
	alive := map[string]bool{"": false}
	for k, s := range c.seen {
		old := s.Sights
		s.Sights = nil
		for _, x := range old {
			lives, ok := alive[x.By]
			if !ok {
				lives = program.Alive(x.By)
				alive[x.By] = lives
			}
			if !lives {
				x.By = ""
			}
			if x.Version == never && !lives && s.Copy == "" {
				continue
			}
			if s.Gone == nil || x.Version != *s.Gone || lives {
				s.add(x.Version, x.By)
			}
		}
		if len(s.Sights) == 0 && s.Copy == "" {
			delete(c.seen, k)
		} else if s.Copy != "" {
			c.copies[c.key(s.Copy)] = k
		}
	}
	return nil
}

// Seen tells whether the cache knows which version of a file programs have seen.
func (c *Cache) Seen(name string) bool {
	c.mu.Lock()
	s, it := c.seen[c.key(name)], c.items[c.key(name)]
	c.mu.Unlock()
	if s != nil || it == nil {
		return s != nil
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.info.Dirty
}

// CopyOf returns the conflict copy of a file that programs have been saving to, and what it was then.
func (c *Cache) CopyOf(name string) (string, *Version) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.seen[c.key(name)]; s != nil && !s.CopyGone {
		return s.Copy, s.CopyIs
	}
	return "", nil
}

// Copied says that the version of a file that the program by saved was put in a copy.
func (c *Cache) Copied(name, to string, e *remote.Entry, by string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seenCopied(name, to, *VersionOf(e), by)
}

// Writer returns the program that last changed a file which is kept here, or "".
func (c *Cache) Writer(name string) string {
	c.mu.Lock()
	it := c.items[c.key(name)]
	c.mu.Unlock()
	if it == nil {
		return ""
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.info.By
}

// Same says that e is the same contents as was, after its time was set.
func (c *Cache) Same(name string, was, e *remote.Entry) {
	if was.Size != e.Size {
		return // then it can't be
	}
	old, v := VersionOf(was), VersionOf(e)
	c.mu.Lock()
	it := c.items[c.key(name)]
	if s := c.seen[c.key(name)]; s != nil {
		s.turned(old, *v)
		c.seenChanged(name)
	}
	if of, ok := c.copies[c.key(name)]; ok {
		if s := c.seen[of]; s != nil && s.CopyIs.is(was) {
			s.CopyIs = v
			c.seenChanged(of)
		}
	}
	if it == nil {
		c.mu.Unlock()
		return
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	c.mu.Unlock()
	if it.info.From.is(was) {
		it.info.From, it.info.ModTime, it.savedAt = v, e.MTime, c.next()
	}
	for _, p := range []**Version{&it.info.Base, &it.info.Over} {
		if it.info.Dirty && (*p).is(was) {
			*p = v
		}
	}
	if err := it.jot(); err != nil {
		c.log.Warn("notes about a file", "err", err)
	}
}
