// Package gcsremote is a drive whose files are the objects of a Google Cloud Storage bucket: a vfs.Remote, so that the
// cache and the file systems of procy mount work on it unchanged.
//
// What a file system needs and a bucket lacks:
//   - Versions: the cache says which version of a file a request expects (size and modification time). Each object has
//     a generation, which changes with every write; this remote keeps the generation of each version that it saw, and
//     sends it as a precondition (ifGenerationMatch), so that a write never replaces what somebody else wrote since.
//   - Folders: a bucket has only names. A folder is a common prefix of names ("a/b/") or an empty placeholder object
//     whose name ends with "/", as the Cloud console and gcsfuse make them. Mkdir makes a placeholder.
//   - Renames: a file is copied (on Google's side) and then deleted. A folder is copied and deleted object by object,
//     which is not atomic: if it is cut off, some files are under the old name and some under the new one (none is
//     lost).
//   - Modification times are in the metadata goog-reserved-file-mtime, in seconds, as gcloud storage and gcsfuse keep
//     them. An object without it has the time it was written.
//
// A name that is a file and a folder at once ("x" and "x/…"), which other tools can make, shows as the file.
package gcsremote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pohcee/procy-server/share/storage/gcs"

	"github.com/pohcee/procy-cli/drive/internal/rclone/diskusage"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// Options of New.
type Options struct {
	Client *gcs.Client
	// Prefix is the folder in the bucket that is the drive: "" (all of the bucket) or a name that ends with "/".
	Prefix string
	// CacheDir is on the disk whose free space Space tells.
	CacheDir string
	// UploadTries is how often a large upload goes on after it broke off (default 5). Each try is retried by the
	// client too.
	UploadTries int
	Log         *slog.Logger
}

// Remote is the drive. Its methods may be called at once.
type Remote struct {
	o    Options
	c    *gcs.Client
	log  *slog.Logger
	born int64 // the time of folders, which a bucket doesn't have

	mu    sync.Mutex
	known map[string]version // by object name: the last version seen

	waitMu sync.Mutex
	okAt   time.Time // of the last call that worked

	up, down atomic.Int64
	nameMu   sync.Mutex
	warned   map[string]bool
}

type version struct{ gen, metagen, size, mtime int64 }

// maxKnown is how many versions are kept. When more are seen, they are forgotten, and found again with a Stat.
const maxKnown = 200_000

// New makes a remote.
func New(o Options) (*Remote, error) {
	if o.Client == nil {
		return nil, errors.New("gcsremote: no client")
	}
	if o.Prefix != "" && !strings.HasSuffix(o.Prefix, "/") {
		o.Prefix += "/"
	}
	if strings.HasPrefix(o.Prefix, "/") || strings.Contains(o.Prefix, "//") {
		return nil, fmt.Errorf("gcsremote: the folder %q in the bucket isn't one", o.Prefix)
	}
	if o.UploadTries <= 0 {
		o.UploadTries = 5
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Remote{
		o: o, c: o.Client, log: o.Log, born: time.Now().Truncate(time.Second).UnixNano(),
		known: map[string]version{}, warned: map[string]bool{},
	}, nil
}

// Transferred returns the bytes uploaded and downloaded since New.
func (r *Remote) Transferred() (up, down int64) { return r.up.Load(), r.down.Load() }

// object is the name of the object of a file; dirName that of the placeholder of a folder, which is also the prefix of
// all that is in it.
func (r *Remote) object(path string) string { return r.o.Prefix + path }

func (r *Remote) dirName(path string) string {
	if path == "" {
		return r.o.Prefix
	}
	return r.o.Prefix + path + "/"
}

func (r *Remote) checkPath(path string) error {
	if path == "" {
		return nil
	}
	if len(r.dirName(path)) > 1024 {
		return &remote.Error{Code: remote.CodeBadName, Message: "The path is too long for a bucket."}
	}
	for part := range strings.SplitSeq(path, "/") {
		if !remote.GoodName(part) || strings.ContainsAny(part, "\r\n") {
			return &remote.Error{Code: remote.CodeBadName, Message: "A bucket can't have a file with this name."}
		}
	}
	return nil
}

// seconds is a time as a bucket keeps it.
func seconds(t time.Time) int64 { return t.Truncate(time.Second).UnixNano() }

func (r *Remote) entryOf(o gcs.Object, name string) *remote.Entry {
	return &remote.Entry{Name: name, Size: o.Size, MTime: seconds(o.MTime)}
}

// note keeps the version of an object that a Stat, List or Read saw. A version of another generation with the size
// and time of the one known is a rewrite by somebody else that the cache can't tell from its own version (it knows
// files by size and time): the known generation stays, so that the next write or read expecting that version finds
// the change, instead of taking the rewrite for it.
func (r *Remote) note(o gcs.Object) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.known[o.Name]; ok && v.gen != o.Generation && v.size == o.Size && v.mtime == seconds(o.MTime) {
		return
	}
	r.keep(o)
}

// noteOwn keeps the version of an object that the cache has from this remote: one it wrote, or whose content it read.
func (r *Remote) noteOwn(o gcs.Object) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keep(o)
}

func (r *Remote) keep(o gcs.Object) {
	if len(r.known) >= maxKnown {
		clear(r.known)
	}
	r.known[o.Name] = version{o.Generation, o.Metageneration, o.Size, seconds(o.MTime)}
}

func (r *Remote) forget(name string) {
	r.mu.Lock()
	delete(r.known, name)
	r.mu.Unlock()
}

func base(path string) string { return path[strings.LastIndexByte(path, '/')+1:] }

// Errors as the cache and the vfs know them.
func changed() error {
	return &remote.Error{Code: remote.CodeChanged, Message: "The file was changed in the bucket."}
}

func notFound() error {
	return &remote.Error{Code: remote.CodeNotFound, Message: "It isn't in the bucket."}
}

// fail turns an error of the client into one of those that the cache and the vfs know.
func fail(err error) error {
	var ae *gcs.Error
	var re *remote.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &re):
		return err
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, gcs.ErrNotFound):
		return &remote.Error{Code: remote.CodeNotFound, Message: err.Error()}
	case errors.Is(err, gcs.ErrPrecondition):
		return &remote.Error{Code: remote.CodeChanged, Message: err.Error()}
	case errors.As(err, &ae):
		switch {
		case ae.Status == http.StatusUnauthorized, ae.Status == http.StatusRequestTimeout,
			ae.Status == http.StatusTooManyRequests, ae.Status >= 500:
			return fmt.Errorf("%w: %v", remote.ErrOffline, err) // a new token, or Google, may come
		case ae.Status == http.StatusForbidden:
			return &remote.Error{Code: remote.CodeDenied, Message: err.Error()}
		case ae.Status == http.StatusBadRequest:
			return &remote.Error{Code: remote.CodeBadRequest, Message: err.Error()}
		}
		return &remote.Error{Code: remote.CodeFailed, Message: err.Error()}
	}
	return fmt.Errorf("%w: %v", remote.ErrOffline, err) // the connection, or no token
}

// generation returns the precondition for a write that expects a version: nil for any, 0 for none. The version
// that the cache expects has to be the one in the bucket now. absent is the error if there is none.
func (r *Remote) generation(ctx context.Context, name string, x *remote.Expect, absent func() error) (*int64, error) {
	switch {
	case x == nil:
		return nil, nil
	case x.Absent:
		zero := int64(0)
		return &zero, nil
	}
	r.mu.Lock()
	v, ok := r.known[name]
	r.mu.Unlock()
	if ok {
		// A generation that this process saw (Stat, List, Read, or its own write) is compared, not size and time:
		// the version the cache expects is the one known, which Google checks, or the bucket changed since.
		if v.size == x.Size && v.mtime == x.MTime {
			return &v.gen, nil // Google refuses the write if it isn't the generation now
		}
		return nil, changed()
	}
	// No generation is known (a new process, or forgotten): size and time are all there is to compare.
	o, err := r.c.Stat(ctx, name)
	if errors.Is(err, gcs.ErrNotFound) {
		r.forget(name)
		return nil, absent()
	}
	if err != nil {
		return nil, fail(err)
	}
	r.note(o)
	if o.Size != x.Size || seconds(o.MTime) != x.MTime {
		return nil, changed()
	}
	return &o.Generation, nil
}

// sure is the context of a request that changes the bucket. It isn't canceled with ctx: a request that is cut off
// on its way may still be done by Google after this returned, and the cache could then not tell what is in the
// bucket. So a change is let finish, and the caller hears of the cancel after it (bounded by the client's timeouts).
func sure(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }

// errStop ends a listing early.
var errStop = errors.New("enough")

// isDir tells whether a folder is there: its placeholder, or something in it.
func (r *Remote) isDir(ctx context.Context, path string) (bool, error) {
	if path == "" {
		return true, nil
	}
	found := false
	err := r.c.List(ctx, r.dirName(path), "/", func(gcs.Object) error {
		found = true
		return errStop
	}, func(string) error {
		found = true
		return errStop
	})
	if err != nil && !errors.Is(err, errStop) {
		return false, fail(err)
	}
	return found, nil
}

func (r *Remote) dirEntry(path string) *remote.Entry {
	return &remote.Entry{Name: base(path), Dir: true, MTime: r.born}
}

// Stat returns a file or folder.
func (r *Remote) Stat(ctx context.Context, path string) (*remote.Entry, error) {
	if err := r.checkPath(path); err != nil {
		return nil, err
	}
	if path == "" {
		return r.dirEntry(""), nil
	}
	o, err := r.c.Stat(ctx, r.object(path))
	if err == nil {
		r.note(o)
		return r.entryOf(o, base(path)), nil
	}
	if !errors.Is(err, gcs.ErrNotFound) {
		return nil, fail(err)
	}
	r.forget(r.object(path))
	dir, err := r.isDir(ctx, path)
	switch {
	case err != nil:
		return nil, err
	case dir:
		return r.dirEntry(path), nil
	}
	return nil, notFound()
}

// List returns what is in a folder.
func (r *Remote) List(ctx context.Context, path string) ([]remote.Entry, error) {
	if err := r.checkPath(path); err != nil {
		return nil, err
	}
	prefix := r.dirName(path)
	var files, dirs []remote.Entry
	there := false // something is in it, also what isn't shown
	err := r.c.List(ctx, prefix, "/", func(o gcs.Object) error {
		there = true
		if o.Name == prefix { // the placeholder
			return nil
		}
		name := o.Name[len(prefix):]
		if !r.goodName(o.Name, name) {
			return nil
		}
		r.note(o)
		files = append(files, *r.entryOf(o, name))
		return nil
	}, func(p string) error {
		there = true
		name := strings.TrimSuffix(p[len(prefix):], "/")
		if r.goodName(p, name) {
			dirs = append(dirs, *r.dirEntry(name))
		}
		return nil
	})
	if err != nil {
		return nil, fail(err)
	}
	if !there && path != "" {
		if _, err := r.c.Stat(ctx, r.object(path)); err == nil {
			return nil, &remote.Error{Code: remote.CodeNotDir, Message: "It is a file."}
		}
		return nil, notFound()
	}
	all := files
	for _, d := range dirs { // a file and a folder of one name: the file
		if !hasName(files, d.Name) {
			all = append(all, d)
		} else {
			r.warn(prefix+d.Name, "a file and a folder have the same name; the folder isn't shown")
		}
	}
	slices.SortFunc(all, func(a, b remote.Entry) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
}

func hasName(all []remote.Entry, name string) bool {
	for _, e := range all {
		if e.Name == name {
			return true
		}
	}
	return false
}

// goodName tells whether a name in the bucket can be a file here, and logs once those that can't.
func (r *Remote) goodName(full, name string) bool {
	if remote.GoodName(name) {
		return true
	}
	r.warn(full, "a name in the bucket can't be a file name here; it isn't shown")
	return false
}

func (r *Remote) warn(name, what string) {
	r.nameMu.Lock()
	defer r.nameMu.Unlock()
	if r.warned[name] || len(r.warned) > 1000 {
		return
	}
	r.warned[name] = true
	r.log.Warn(what, "name", name)
}

// Space returns the free space of the cache's disk, which is what can be written before it is uploaded, and a large
// total: a bucket has no size.
func (r *Remote) Space(context.Context) (total, free int64, err error) {
	const large = 1 << 50
	if r.o.CacheDir == "" {
		return large, large / 2, nil
	}
	u, err := diskusage.New(r.o.CacheDir)
	if err != nil {
		return 0, 0, err
	}
	free = int64(min(u.Available, 1<<62)) //nolint:gosec // G115: capped
	return max(large, 2*free), free, nil
}

// SetTime sets when a file was changed. It answers CodeChanged if the file isn't as expect says.
func (r *Remote) SetTime(ctx context.Context, path string, mtime int64, x *remote.Expect) (*remote.Entry, error) {
	if err := r.checkPath(path); err != nil {
		return nil, err
	}
	name := r.object(path)
	o, err := r.c.Stat(ctx, name)
	if errors.Is(err, gcs.ErrNotFound) {
		r.forget(name)
		if dir, err := r.isDir(ctx, path); err != nil || dir {
			if err != nil {
				return nil, err
			}
			return r.dirEntry(path), nil // a folder has no time to keep
		}
		return nil, notFound()
	}
	if err != nil {
		return nil, fail(err)
	}
	if x != nil && (x.Absent || o.Size != x.Size || seconds(o.MTime) != x.MTime) {
		r.note(o)
		return nil, changed()
	}
	if x != nil {
		r.mu.Lock()
		v, ok := r.known[name]
		r.mu.Unlock()
		if ok && (v.gen != o.Generation || v.size != x.Size || v.mtime != x.MTime) { // see generation
			r.forget(name)
			return nil, changed()
		}
	}
	// Both the generation and the metageneration must still be the ones just read, so a write by somebody else
	// between the Stat and this never gets our time.
	n, err := r.c.SetMTimeIf(sure(ctx), name, o.Generation, o.Metageneration, time.Unix(0, mtime))
	if errors.Is(err, gcs.ErrPrecondition) {
		r.forget(name)
		return nil, changed()
	}
	if err != nil {
		return nil, fail(err)
	}
	if n.Generation != o.Generation { // written meanwhile: that one has our time now, but isn't ours
		r.note(n)
		return nil, changed()
	}
	r.noteOwn(n)
	return r.entryOf(n, base(path)), nil
}

// Mkdir makes a folder: an empty object whose name ends with "/".
func (r *Remote) Mkdir(ctx context.Context, path string) error {
	if err := r.checkPath(path); err != nil {
		return err
	}
	if path == "" {
		return &remote.Error{Code: remote.CodeExists, Message: "It is there."}
	}
	exists := &remote.Error{Code: remote.CodeExists, Message: "It is there."}
	if _, err := r.c.Stat(ctx, r.object(path)); err == nil {
		return exists
	} else if !errors.Is(err, gcs.ErrNotFound) {
		return fail(err)
	}
	if dir, err := r.isDir(ctx, path); err != nil || dir {
		if err != nil {
			return err
		}
		return exists
	}
	zero := int64(0)
	_, err := r.c.Put(sure(ctx), r.dirName(path), bytes.NewReader(nil), 0, gcs.PutOptions{IfGenerationMatch: &zero})
	if errors.Is(err, gcs.ErrPrecondition) {
		return exists
	}
	return fail(err)
}

// Remove deletes a file, or an empty folder if dir is set.
func (r *Remote) Remove(ctx context.Context, path string, dir bool) error {
	if err := r.checkPath(path); err != nil {
		return err
	}
	if dir {
		return r.rmdir(ctx, path)
	}
	return r.remove(ctx, path, nil)
}

// RemoveIf deletes a file that is still as expected. Else the error is CodeChanged.
func (r *Remote) RemoveIf(ctx context.Context, path string, x *remote.Expect) error {
	if err := r.checkPath(path); err != nil {
		return err
	}
	return r.remove(ctx, path, x)
}

func (r *Remote) remove(ctx context.Context, path string, x *remote.Expect) error {
	if path == "" {
		return &remote.Error{Code: remote.CodeIsDir, Message: "It is a folder."}
	}
	name := r.object(path)
	gen, err := r.generation(ctx, name, x, notFound)
	if err != nil {
		if remote.Code(err) == remote.CodeNotFound {
			return r.notAFile(ctx, path)
		}
		return err
	}
	err = r.c.Delete(sure(ctx), name, gen)
	r.forget(name)
	if errors.Is(err, gcs.ErrNotFound) {
		return r.notAFile(ctx, path)
	}
	return fail(err)
}

// notAFile is the error for a file that isn't there: it may be a folder.
func (r *Remote) notAFile(ctx context.Context, path string) error {
	if dir, err := r.isDir(ctx, path); err != nil || dir {
		if err != nil {
			return err
		}
		return &remote.Error{Code: remote.CodeIsDir, Message: "It is a folder."}
	}
	return notFound()
}

func (r *Remote) rmdir(ctx context.Context, path string) error {
	if path == "" {
		return &remote.Error{Code: remote.CodeDenied, Message: "The drive itself can't be deleted."}
	}
	prefix := r.dirName(path)
	others := false
	var placeholder *gcs.Object
	err := r.c.List(ctx, prefix, "", func(o gcs.Object) error {
		if o.Name != prefix {
			others = true
			return errStop
		}
		placeholder = &o
		return nil
	}, nil)
	switch {
	case err != nil && !errors.Is(err, errStop):
		return fail(err)
	case others, placeholder != nil && placeholder.Size > 0: // data of another tool in "dir/" isn't deleted
		return &remote.Error{Code: remote.CodeNotEmpty, Message: "The folder isn't empty."}
	}
	var gen *int64
	if placeholder != nil {
		gen = &placeholder.Generation
	}
	err = r.c.Delete(sure(ctx), prefix, gen)
	if errors.Is(err, gcs.ErrPrecondition) {
		return &remote.Error{Code: remote.CodeNotEmpty, Message: "The folder was written meanwhile."}
	}
	if errors.Is(err, gcs.ErrNotFound) {
		if _, err := r.c.Stat(ctx, r.object(path)); err == nil {
			return &remote.Error{Code: remote.CodeNotDir, Message: "It is a file."}
		}
		return notFound()
	}
	return fail(err)
}

// Rename gives a file or folder another path. If the file that it replaces isn't as expect says, the error is
// CodeChanged; nil is anything. A folder is renamed object by object: see the package's comment.
func (r *Remote) Rename(ctx context.Context, from, to string, replace bool, x *remote.Expect) (*remote.Entry, error) {
	if err := errors.Join(r.checkPath(from), r.checkPath(to)); err != nil {
		return nil, err
	}
	if from == "" || to == "" {
		return nil, &remote.Error{Code: remote.CodeDenied, Message: "The drive itself can't be renamed."}
	}
	src, err := r.c.Stat(ctx, r.object(from))
	switch {
	case err == nil:
		return r.renameFile(ctx, src, from, to, replace, x)
	case !errors.Is(err, gcs.ErrNotFound):
		return nil, fail(err)
	}
	r.forget(r.object(from))
	dir, err := r.isDir(ctx, from)
	switch {
	case err != nil:
		return nil, err
	case !dir:
		return nil, notFound()
	}
	return r.renameDir(ctx, from, to, replace, x)
}

func (r *Remote) renameFile(ctx context.Context, src gcs.Object, from, to string, replace bool, x *remote.Expect) (*remote.Entry, error) {
	if from == to {
		return r.entryOf(src, base(to)), nil
	}
	dst := r.object(to)
	var gen *int64
	switch {
	case x != nil:
		var err error
		if gen, err = r.generation(ctx, dst, x, changed); err != nil {
			return nil, err
		}
	case !replace:
		zero := int64(0)
		gen = &zero
	}
	if gen == nil || *gen == 0 { // over a folder? Only that would be in the way of a new file.
		if dir, err := r.isDir(ctx, to); err != nil || dir {
			if err != nil {
				return nil, err
			}
			if !replace {
				return nil, &remote.Error{Code: remote.CodeExists, Message: "A folder has the name."}
			}
			return nil, &remote.Error{Code: remote.CodeIsDir, Message: "A folder has the name."}
		}
	}
	since := time.Now()
	o, err := r.c.Copy(sure(ctx), src.Name, src.Generation, dst, gen)
	if err != nil {
		if done, ok := r.copied(ctx, src, dst, since, err); ok {
			o, err = done, nil
		}
	}
	switch {
	case errors.Is(err, gcs.ErrPrecondition) && x == nil:
		return nil, &remote.Error{Code: remote.CodeExists, Message: "A file has the name."}
	case errors.Is(err, gcs.ErrPrecondition): // not the version known: the next Stat finds the one there
		r.forget(dst)
		return nil, changed()
	case errors.Is(err, gcs.ErrNotFound): // the source was replaced meanwhile
		r.forget(src.Name)
		return nil, changed()
	case err != nil:
		return nil, fail(err)
	}
	r.noteOwn(o)
	if err := r.c.Delete(sure(ctx), src.Name, &src.Generation); err != nil && !errors.Is(err, gcs.ErrNotFound) {
		// Somebody wrote the old name meanwhile: that file stays. Ours is under the new name.
		r.log.Warn("the old name of a renamed file was written meanwhile, so it stays", "name", src.Name, "err", err)
	}
	r.forget(src.Name)
	return r.entryOf(o, base(to)), nil
}

// copySkew is how far Google's clock may be behind this computer's, for copied.
const copySkew = 2 * time.Minute

// copied tells whether dst is a copy of src after an error of Copy that may hide a copy that was done: a lost answer,
// or a retry that found the copy of the first attempt in the way. A copy keeps the metadata of the source, and is
// written after since: a file that was there before isn't taken for it, even if it has the same content.
func (r *Remote) copied(ctx context.Context, src gcs.Object, dst string, since time.Time, err error) (gcs.Object, bool) {
	if !errors.Is(err, gcs.ErrPrecondition) && !errors.Is(fail(err), remote.ErrOffline) {
		return gcs.Object{}, false
	}
	o, serr := r.c.Stat(ctx, dst)
	if serr != nil || o.Generation == src.Generation {
		return gcs.Object{}, false
	}
	same := o.Size == src.Size && o.HasCRC32C && src.HasCRC32C && o.CRC32C == src.CRC32C &&
		o.Metadata[gcs.MTimeKey] == src.Metadata[gcs.MTimeKey] &&
		!o.Updated.Before(since.Add(-copySkew))
	return o, same
}

func (r *Remote) renameDir(ctx context.Context, from, to string, replace bool, x *remote.Expect) (*remote.Entry, error) {
	if to == from || strings.HasPrefix(to, from+"/") {
		return nil, &remote.Error{Code: remote.CodeBadRequest, Message: "A folder can't go into itself."}
	}
	if x != nil && !x.Absent {
		return nil, changed() // the cache expects a file there
	}
	switch _, err := r.c.Stat(ctx, r.object(to)); {
	case err == nil && !replace:
		return nil, &remote.Error{Code: remote.CodeExists, Message: "A file has the name."}
	case err == nil:
		return nil, &remote.Error{Code: remote.CodeNotDir, Message: "A file has the name."}
	case !errors.Is(err, gcs.ErrNotFound):
		return nil, fail(err)
	}
	if dir, err := r.isDir(ctx, to); err != nil || dir {
		if err != nil {
			return nil, err
		}
		if !replace {
			return nil, &remote.Error{Code: remote.CodeExists, Message: "A folder has the name."}
		}
		return nil, &remote.Error{Code: remote.CodeIsDir, Message: "A folder has the name."}
	}
	oldPrefix, newPrefix := r.dirName(from), r.dirName(to)
	var all []gcs.Object
	if err := r.c.List(ctx, oldPrefix, "", func(o gcs.Object) error {
		all = append(all, o)
		return nil
	}, nil); err != nil {
		return nil, fail(err)
	}
	zero := int64(0)
	for _, o := range all {
		dst := newPrefix + o.Name[len(oldPrefix):]
		if err := gcs.ValidName(dst); err != nil {
			return nil, &remote.Error{Code: remote.CodeBadName, Message: "A name in the folder would be too long: " + err.Error()}
		}
		since := time.Now()
		n, err := r.c.Copy(sure(ctx), o.Name, o.Generation, dst, &zero)
		if err != nil {
			if done, ok := r.copied(ctx, o, dst, since, err); ok {
				n, err = done, nil
			}
		}
		switch {
		case errors.Is(err, gcs.ErrNotFound): // deleted or replaced meanwhile: what is there now stays
			continue
		case errors.Is(err, gcs.ErrPrecondition):
			return nil, &remote.Error{Code: remote.CodeExists, Message: "A file was made in the new folder meanwhile: " + dst}
		case err != nil:
			return nil, fail(err)
		}
		r.noteOwn(n)
		if err := r.c.Delete(sure(ctx), o.Name, &o.Generation); err != nil && !errors.Is(err, gcs.ErrNotFound) {
			r.log.Warn("a file of a renamed folder was written meanwhile, so it stays", "name", o.Name, "err", err)
		}
		r.forget(o.Name)
	}
	return r.dirEntry(to), nil
}

// readBuffer is how much Read passes to each at once.
const readBuffer = 256 << 10

// Read passes a part of a file to each, in order. length 0 is up to the end. With expect, the version has to be the
// one in the bucket; the read keeps to it even if the file is written meanwhile.
func (r *Remote) Read(ctx context.Context, path string, off, length int64, x *remote.Expect, each func([]byte) error) (*remote.Entry, error) {
	if err := r.checkPath(path); err != nil {
		return nil, err
	}
	if path == "" {
		return nil, &remote.Error{Code: remote.CodeIsDir, Message: "It is a folder."}
	}
	name := r.object(path)
	var entry *remote.Entry
	var gen int64
	if x != nil && !x.Absent {
		g, err := r.generation(ctx, name, x, notFound)
		if err != nil {
			if remote.Code(err) == remote.CodeNotFound {
				return nil, r.notAFile(ctx, path)
			}
			return nil, err
		}
		gen, entry = *g, &remote.Entry{Name: base(path), Size: x.Size, MTime: x.MTime}
	} else {
		o, err := r.c.Stat(ctx, name)
		if errors.Is(err, gcs.ErrNotFound) {
			r.forget(name)
			return nil, r.notAFile(ctx, path)
		}
		if err != nil {
			return nil, fail(err)
		}
		if x != nil { // Absent
			r.note(o)
			return nil, changed()
		}
		r.noteOwn(o) // the content read is of this generation
		gen, entry = o.Generation, r.entryOf(o, base(path))
	}
	n := int64(-1)
	if length > 0 {
		n = length
	}
	if off >= entry.Size {
		return entry, nil
	}
	rc, err := r.c.Read(ctx, name, gen, off, n)
	if err != nil {
		if errors.Is(err, gcs.ErrNotFound) {
			r.forget(name)
			return nil, changed()
		}
		return nil, fail(err)
	}
	defer func() { _ = rc.Close() }()
	buf := make([]byte, readBuffer)
	for {
		k, err := rc.Read(buf) // what came: programs wait for the first bytes
		if k > 0 {
			r.down.Add(int64(k))
			if err := each(buf[:k]); err != nil {
				return nil, err
			}
		}
		switch {
		case errors.Is(err, io.EOF):
			return entry, nil
		case errors.Is(err, gcs.ErrNotFound):
			r.forget(name)
			return nil, changed()
		case err != nil:
			return nil, fail(err)
		}
	}
}

// Put saves a file: in one request up to gcs.MaxPutSize, else as a resumable upload, which goes on where it broke
// off. Google checks the CRC32C of what it gets. If nobody knows whether it was saved, the error is remote.ErrUnknown.
func (r *Remote) Put(ctx context.Context, path string, size, mtime int64, x *remote.Expect, from io.ReaderAt) (*remote.Entry, error) {
	if err := r.checkPath(path); err != nil {
		return nil, err
	}
	if path == "" {
		return nil, &remote.Error{Code: remote.CodeIsDir, Message: "It is a folder."}
	}
	name := r.object(path)
	gen, err := r.generation(ctx, name, x, changed)
	if err != nil {
		return nil, err
	}
	h := gcs.NewCRC32C()
	if _, err := io.Copy(h, io.NewSectionReader(from, 0, size)); err != nil {
		return nil, fmt.Errorf("the file in the cache can't be read: %w", err)
	}
	sum := h.Sum32()
	o := gcs.PutOptions{IfGenerationMatch: gen, MTime: time.Unix(0, mtime), CRC32C: &sum}
	var obj gcs.Object
	if size <= gcs.MaxPutSize {
		obj, err = r.c.Put(sure(ctx), name, io.NewSectionReader(from, 0, size), size, o)
	} else {
		obj, err = r.upload(ctx, name, size, o, from)
	}
	switch {
	case errors.Is(err, gcs.ErrPrecondition):
		r.forget(name)
		return nil, changed()
	case err != nil:
		r.forget(name) // it may be ours now (a lost answer, or a cancel after the last chunk): a Stat finds out
		err = fail(err)
		if errors.Is(err, remote.ErrOffline) {
			return nil, fmt.Errorf("%w: %w", remote.ErrUnknown, err)
		}
		return nil, err
	}
	r.up.Add(size)
	r.noteOwn(obj)
	return r.entryOf(obj, base(path)), nil
}

// upload sends a large file, and goes on where it stopped if it breaks off. A cancel stops it between chunks: Google
// makes the object only with the last one.
func (r *Remote) upload(ctx context.Context, name string, size int64, o gcs.PutOptions, from io.ReaderAt) (obj gcs.Object, err error) {
	defer func() { err = redact(err) }()
	u, err := r.c.StartUpload(ctx, name, size, o)
	if err != nil {
		return gcs.Object{}, err
	}
	from = untilDone{from, ctx}
	for try := 1; ; try++ {
		obj, err := u.Send(sure(ctx), from, nil)
		if ctx.Err() != nil && err != nil {
			return obj, ctx.Err()
		}
		if err == nil || try >= r.o.UploadTries || errors.Is(err, gcs.ErrPrecondition) {
			return obj, err
		}
		r.log.Info("an upload broke off; it goes on", "name", name, "at", u.Offset(), "err", redact(err))
		select {
		case <-time.After(time.Duration(try) * time.Second):
		case <-ctx.Done():
			return gcs.Object{}, ctx.Err()
		}
		next, rerr := r.c.ResumeUpload(ctx, u.URI(), size)
		if rerr != nil {
			if errors.Is(rerr, gcs.ErrNotFound) { // the session is over: the file may be saved, or not
				return gcs.Object{}, err
			}
			continue
		}
		u = next
	}
}

// redact hides the addresses in an error of an upload: the address of an upload session (its upload_id) lets anybody
// who has it write the file, so it is never logged or shown in the status. errors.Is and As still find what is in it.
func redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if clean := uploadID.ReplaceAllString(urlQuery.ReplaceAllString(msg, "$1"), "upload_id=…"); clean != msg {
		return redacted{err, clean}
	}
	return err
}

// urlQuery is the query of an address in a message (up to a space or quote); uploadID the id of a session anywhere,
// as in an address without a scheme.
var (
	urlQuery = regexp.MustCompile(`(?i)(https?://[^\s"'?]*)\?[^\s"']*`)
	uploadID = regexp.MustCompile(`(?i)upload_id=[^&\s"']+`)
)

type redacted struct {
	err error
	msg string
}

func (r redacted) Error() string { return r.msg }
func (r redacted) Unwrap() error { return r.err }

// untilDone reads until ctx ends: then an upload stops before its next chunk.
type untilDone struct {
	io.ReaderAt
	ctx context.Context
}

func (u untilDone) ReadAt(b []byte, off int64) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.ReaderAt.ReadAt(b, off)
}

// WaitConnected waits until the bucket answers: a token is there and a listing works.
func (r *Remote) WaitConnected(ctx context.Context) error {
	for pause := 500 * time.Millisecond; ; pause = min(2*pause, 30*time.Second) {
		r.waitMu.Lock()
		ok := time.Since(r.okAt) < 2*time.Second
		var err error
		if !ok {
			err = r.probe(ctx)
			if err == nil {
				r.okAt = time.Now()
			}
		}
		r.waitMu.Unlock()
		if ok || err == nil {
			return nil
		}
		r.log.Debug("the bucket doesn't answer", "err", err)
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// probe is a cheap call: the first entry of the drive's folder.
func (r *Remote) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := r.c.List(ctx, r.o.Prefix, "/", func(gcs.Object) error { return errStop }, func(string) error { return errStop })
	if errors.Is(err, errStop) {
		return nil
	}
	return err
}

// Probe tells whether the bucket can be listed now: nil, or why not.
func (r *Remote) Probe(ctx context.Context) error {
	if err := r.probe(ctx); err != nil {
		return fail(err)
	}
	r.waitMu.Lock()
	r.okAt = time.Now()
	r.waitMu.Unlock()
	return nil
}
