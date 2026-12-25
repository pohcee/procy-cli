package gcsremote

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pohcee/procy-server/share/storage/gcs"
	"github.com/pohcee/procy-server/share/storage/gcs/gcstest"
	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/remote"
)

func newRemote(t *testing.T, prefix string) (*Remote, *gcstest.Fake) {
	t.Helper()
	f := gcstest.New(t)
	r, err := New(Options{Client: f.Client(t), Prefix: prefix, CacheDir: t.TempDir()})
	require.NoError(t, err)
	return r, f
}

func put(t *testing.T, r *Remote, path, data string, x *remote.Expect) (*remote.Entry, error) {
	t.Helper()
	return r.Put(t.Context(), path, int64(len(data)), time.Unix(1_800_000_000, 0).UnixNano(), x, strings.NewReader(data))
}

func read(t *testing.T, r *Remote, path string, off, n int64, x *remote.Expect) (string, error) {
	t.Helper()
	var b bytes.Buffer
	_, err := r.Read(t.Context(), path, off, n, x, func(p []byte) error { b.Write(p); return nil })
	return b.String(), err
}

func names(all []remote.Entry) []string {
	out := []string{}
	for _, e := range all {
		n := e.Name
		if e.Dir {
			n += "/"
		}
		out = append(out, n)
	}
	return out
}

func TestPutStatReadList(t *testing.T) {
	r, f := newRemote(t, "drive/")
	odd := "a b#?%+&=;ü 雨 [1].txt"
	e, err := put(t, r, "docs/"+odd, "hello", &remote.Expect{Absent: true})
	require.NoError(t, err)
	require.Equal(t, int64(5), e.Size)
	require.Equal(t, time.Unix(1_800_000_000, 0).UnixNano(), e.MTime)
	data, o, ok := f.Object("drive/docs/" + odd)
	require.True(t, ok)
	require.Equal(t, "hello", string(data))
	require.Equal(t, "1800000000", o.Metadata[gcs.MTimeKey])

	s, err := r.Stat(t.Context(), "docs/"+odd)
	require.NoError(t, err)
	require.Equal(t, *e, *s)
	d, err := r.Stat(t.Context(), "docs")
	require.NoError(t, err)
	require.True(t, d.Dir)
	_, err = r.Stat(t.Context(), "nothing")
	require.Equal(t, remote.CodeNotFound, remote.Code(err))

	all, err := r.List(t.Context(), "")
	require.NoError(t, err)
	require.Equal(t, []string{"docs/"}, names(all))
	all, err = r.List(t.Context(), "docs")
	require.NoError(t, err)
	require.Equal(t, []string{odd}, names(all))

	got, err := read(t, r, "docs/"+odd, 0, 0, nil)
	require.NoError(t, err)
	require.Equal(t, "hello", got)
	got, err = read(t, r, "docs/"+odd, 1, 3, e.Expected())
	require.NoError(t, err)
	require.Equal(t, "ell", got)
	got, err = read(t, r, "docs/"+odd, 5, 0, e.Expected())
	require.NoError(t, err)
	require.Empty(t, got)

	_, err = r.List(t.Context(), "docs/"+odd)
	require.Equal(t, remote.CodeNotDir, remote.Code(err))
	_, err = r.List(t.Context(), "none")
	require.Equal(t, remote.CodeNotFound, remote.Code(err))
	_, err = read(t, r, "docs", 0, 0, nil)
	require.Equal(t, remote.CodeIsDir, remote.Code(err))
}

func TestPreconditions(t *testing.T) {
	r, f := newRemote(t, "")
	e, err := put(t, r, "f", "one", &remote.Expect{Absent: true})
	require.NoError(t, err)
	_, err = put(t, r, "f", "two", &remote.Expect{Absent: true})
	require.Equal(t, remote.CodeChanged, remote.Code(err), "a new file where one is")

	e2, err := put(t, r, "f", "two!", e.Expected())
	require.NoError(t, err)
	_, err = put(t, r, "f", "three", e.Expected())
	require.Equal(t, remote.CodeChanged, remote.Code(err), "an old version")

	// Somebody else writes it, with the same size: the generation tells.
	f.PutObject("f", []byte("TWO!"), time.Unix(0, e2.MTime))
	_, err = put(t, r, "f", "mine", e2.Expected())
	require.Equal(t, remote.CodeChanged, remote.Code(err))
	_, err = read(t, r, "f", 0, 0, &remote.Expect{Size: 4, MTime: e2.MTime - int64(time.Second)})
	require.Equal(t, remote.CodeChanged, remote.Code(err))

	// A version that this remote didn't see yet is found with a Stat.
	r2, err := New(Options{Client: f.Client(t)})
	require.NoError(t, err)
	got, err := read(t, r2, "f", 0, 0, e2.Expected())
	require.NoError(t, err)
	require.Equal(t, "TWO!", got)

	_, err = put(t, r, "gone", "x", &remote.Expect{Size: 1, MTime: 1})
	require.Equal(t, remote.CodeChanged, remote.Code(err), "a version of a file that isn't there")
	require.NoError(t, r.RemoveIf(t.Context(), "f", e2.Expected()), "the version is the same")
	_, ok := f.Names(), false
	_, _, ok = f.Object("f")
	require.False(t, ok)
	err = r.RemoveIf(t.Context(), "f", e2.Expected())
	require.Equal(t, remote.CodeNotFound, remote.Code(err))

	e3, err := put(t, r, "g", "g1", nil)
	require.NoError(t, err)
	f.PutObject("g", []byte("g2"), time.Unix(0, e3.MTime))
	require.Equal(t, remote.CodeChanged, remote.Code(r.RemoveIf(t.Context(), "g", e3.Expected())))
	_, _, ok = f.Object("g")
	require.True(t, ok)
}

func TestSetTime(t *testing.T) {
	r, f := newRemote(t, "")
	e, err := put(t, r, "f", "one", nil)
	require.NoError(t, err)
	later := time.Unix(1_900_000_000, 0).UnixNano()
	n, err := r.SetTime(t.Context(), "f", later, e.Expected())
	require.NoError(t, err)
	require.Equal(t, later, n.MTime)
	_, err = r.SetTime(t.Context(), "f", later, e.Expected())
	require.Equal(t, remote.CodeChanged, remote.Code(err))
	_, o, _ := f.Object("f")
	require.Equal(t, "1900000000", o.Metadata[gcs.MTimeKey])
	_, err = r.SetTime(t.Context(), "nothing", later, nil)
	require.Equal(t, remote.CodeNotFound, remote.Code(err))
}

func TestFolders(t *testing.T) {
	r, f := newRemote(t, "p/")
	require.NoError(t, r.Mkdir(t.Context(), "empty"))
	require.Equal(t, remote.CodeExists, remote.Code(r.Mkdir(t.Context(), "empty")))
	_, _, ok := f.Object("p/empty/")
	require.True(t, ok, "a placeholder")
	all, err := r.List(t.Context(), "empty")
	require.NoError(t, err)
	require.Empty(t, all, "the placeholder isn't a file")

	f.PutObject("p/implicit/deep/x", []byte("x"), time.Now())
	all, err = r.List(t.Context(), "")
	require.NoError(t, err)
	require.Equal(t, []string{"empty/", "implicit/"}, names(all))
	require.Equal(t, remote.CodeExists, remote.Code(r.Mkdir(t.Context(), "implicit")))
	require.Equal(t, remote.CodeNotEmpty, remote.Code(r.Remove(t.Context(), "implicit", true)))
	require.Equal(t, remote.CodeIsDir, remote.Code(r.Remove(t.Context(), "implicit", false)))

	require.NoError(t, r.Remove(t.Context(), "empty", true))
	_, err = r.Stat(t.Context(), "empty")
	require.Equal(t, remote.CodeNotFound, remote.Code(err))
	require.Equal(t, remote.CodeNotFound, remote.Code(r.Remove(t.Context(), "empty", true)))

	_, err = put(t, r, "file", "f", nil)
	require.NoError(t, err)
	require.Equal(t, remote.CodeExists, remote.Code(r.Mkdir(t.Context(), "file")))
	require.Equal(t, remote.CodeNotDir, remote.Code(r.Remove(t.Context(), "file", true)))

	// Placeholders in a folder: the folder and a file in it.
	require.NoError(t, r.Mkdir(t.Context(), "a"))
	require.NoError(t, r.Mkdir(t.Context(), "a/b"))
	_, err = put(t, r, "a/b/c", "c", nil)
	require.NoError(t, err)
	all, err = r.List(t.Context(), "a")
	require.NoError(t, err)
	require.Equal(t, []string{"b/"}, names(all))
}

func TestFileAndFolderOfOneName(t *testing.T) {
	r, f := newRemote(t, "")
	f.PutObject("x", []byte("file"), time.Now())
	f.PutObject("x/y", []byte("in the folder"), time.Now())
	f.PutObject("bad//name", []byte("?"), time.Now())
	all, err := r.List(t.Context(), "")
	require.NoError(t, err)
	require.Equal(t, []string{"bad/", "x"}, names(all), "the file, not the folder x")
	all, err = r.List(t.Context(), "bad")
	require.NoError(t, err)
	require.Empty(t, all, "an empty name isn't shown")
}

func TestRenameFile(t *testing.T) {
	r, f := newRemote(t, "")
	a, err := put(t, r, "a", "A", nil)
	require.NoError(t, err)
	b, err := put(t, r, "b", "BB", nil)
	require.NoError(t, err)
	_, err = r.Rename(t.Context(), "a", "b", false, nil)
	require.Equal(t, remote.CodeExists, remote.Code(err))
	f.PutObject("b", []byte("bb"), time.Unix(0, b.MTime))
	_, err = r.Rename(t.Context(), "a", "b", true, b.Expected())
	require.Equal(t, remote.CodeChanged, remote.Code(err), "somebody wrote b meanwhile")
	b, err = r.Stat(t.Context(), "b")
	require.NoError(t, err)
	e, err := r.Rename(t.Context(), "a", "b", true, b.Expected())
	require.NoError(t, err)
	require.Equal(t, a.Size, e.Size)
	require.Equal(t, a.MTime, e.MTime, "the time goes with the file")
	require.Equal(t, []string{"b"}, f.Names())

	_, err = r.Rename(t.Context(), "b", "c/d", false, &remote.Expect{Absent: true})
	require.NoError(t, err)
	got, err := read(t, r, "c/d", 0, 0, nil)
	require.NoError(t, err)
	require.Equal(t, "A", got)
	_, err = r.Rename(t.Context(), "nothing", "x", false, nil)
	require.Equal(t, remote.CodeNotFound, remote.Code(err))

	require.NoError(t, r.Mkdir(t.Context(), "dir"))
	_, err = r.Rename(t.Context(), "c/d", "dir", true, nil)
	require.Equal(t, remote.CodeIsDir, remote.Code(err))
	_, err = r.Rename(t.Context(), "c/d", "dir", false, nil)
	require.Equal(t, remote.CodeExists, remote.Code(err))
}

func TestRenameFolder(t *testing.T) {
	r, f := newRemote(t, "root/")
	require.NoError(t, r.Mkdir(t.Context(), "old"))
	require.NoError(t, r.Mkdir(t.Context(), "old/sub"))
	for _, n := range []string{"old/1", "old/sub/2", "old/sub/3"} {
		_, err := put(t, r, n, n, nil)
		require.NoError(t, err)
	}
	_, err := put(t, r, "other", "o", nil)
	require.NoError(t, err)
	_, err = r.Rename(t.Context(), "old", "other", false, nil)
	require.Equal(t, remote.CodeExists, remote.Code(err))
	_, err = r.Rename(t.Context(), "old", "old/sub/x", false, nil)
	require.Equal(t, remote.CodeBadRequest, remote.Code(err))
	e, err := r.Rename(t.Context(), "old", "new", false, nil)
	require.NoError(t, err)
	require.True(t, e.Dir)
	require.Equal(t, []string{"root/new/", "root/new/1", "root/new/sub/", "root/new/sub/2", "root/new/sub/3", "root/other"}, f.Names())
	got, err := read(t, r, "new/sub/3", 0, 0, nil)
	require.NoError(t, err)
	require.Equal(t, "old/sub/3", got)
}

func TestLargeFileIsUploadedInChunksAndGoesOn(t *testing.T) {
	r, f := newRemote(t, "")
	data := bytes.Repeat([]byte("0123456789abcdef"), (gcs.MaxPutSize+3<<20)/16)
	f.CutUpload(300 << 10)
	e, err := r.Put(t.Context(), "big", int64(len(data)), time.Now().UnixNano(), &remote.Expect{Absent: true}, bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), e.Size)
	got, _, ok := f.Object("big")
	require.True(t, ok)
	require.True(t, bytes.Equal(data, got))
	require.Positive(t, f.Calls(gcstest.OpStart))
	require.Zero(t, f.Calls(gcstest.OpPut))
	up, _ := r.Transferred()
	require.Equal(t, int64(len(data)), up)

	part, err := read(t, r, "big", 9<<20, 16, e.Expected())
	require.NoError(t, err)
	require.Equal(t, string(data[9<<20:9<<20+16]), part, "only what is asked for")
	_, down := r.Transferred()
	require.Equal(t, int64(16), down)
}

func TestErrors(t *testing.T) {
	r, f := newRemote(t, "")
	f.Fail(gcstest.OpStat, 1, 403)
	_, err := r.Stat(t.Context(), "x")
	require.Equal(t, remote.CodeDenied, remote.Code(err))
	f.Fail(gcstest.OpStat, 10, 503)
	_, err = r.Stat(t.Context(), "x")
	require.ErrorIs(t, err, remote.ErrOffline)
	f.Fail(gcstest.OpPut, 10, 503)
	_, err = put(t, r, "x", "x", nil)
	require.ErrorIs(t, err, remote.ErrUnknown, "the cache finds out whether it was saved")
	_, err = r.Stat(t.Context(), "bad\nname")
	require.Equal(t, remote.CodeBadName, remote.Code(err))
	_, err = r.Stat(t.Context(), strings.Repeat("n", 1030))
	require.Equal(t, remote.CodeBadName, remote.Code(err))
}

func TestWaitConnected(t *testing.T) {
	r, f := newRemote(t, "")
	f.Fail(gcstest.OpList, 8, 503) // more than the client's retries
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, r.WaitConnected(ctx))
	require.NoError(t, r.Probe(ctx))
	f.Fail(gcstest.OpList, 1, 403)
	require.Equal(t, remote.CodeDenied, remote.Code(r.Probe(ctx)))
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	r.okAt = time.Time{}
	f.Fail(gcstest.OpList, 100, 503)
	require.True(t, errors.Is(r.WaitConnected(ctx), context.DeadlineExceeded))
}

func TestSpace(t *testing.T) {
	r, _ := newRemote(t, "")
	total, free, err := r.Space(t.Context())
	require.NoError(t, err)
	require.Positive(t, free)
	require.Greater(t, total, free)
}

func TestLostAnswers(t *testing.T) {
	r, f := newRemote(t, "")
	_, err := put(t, r, "a", "A", nil)
	require.NoError(t, err)
	f.LoseAnswer(gcstest.OpCopy, 1)
	_, err = r.Rename(t.Context(), "a", "b", false, nil)
	require.NoError(t, err, "the copy was done; only its answer was lost")
	require.Equal(t, []string{"b"}, f.Names())

	f.LoseAnswer(gcstest.OpPut, 1)
	_, err = put(t, r, "c", "C", &remote.Expect{Absent: true})
	require.NoError(t, err)
	f.LoseAnswer(gcstest.OpDelete, 1)
	require.NoError(t, r.Remove(t.Context(), "c", false))
	require.Equal(t, []string{"b"}, f.Names())
}

func TestReadGoesOnAfterABreak(t *testing.T) {
	r, f := newRemote(t, "")
	data := strings.Repeat("abcdefgh", 100_000)
	f.PutObject("f", []byte(data), time.Now())
	f.CutRead(300_000)
	got, err := read(t, r, "f", 0, 0, nil)
	require.NoError(t, err)
	require.Equal(t, data, got)
}

// A save that is canceled isn't done after Put returned: the cache would not know of it.
func TestCanceledPutIsDoneOrNot(t *testing.T) {
	r, f := newRemote(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := r.Put(ctx, "f", 1, time.Now().UnixNano(), nil, strings.NewReader("x"))
	_, _, there := f.Object("f")
	require.Equal(t, err == nil, there)

	data := bytes.Repeat([]byte("x"), gcs.MaxPutSize+1)
	_, err = r.Put(ctx, "big", int64(len(data)), time.Now().UnixNano(), nil, bytes.NewReader(data))
	require.ErrorIs(t, err, context.Canceled)
	_, _, there = f.Object("big")
	require.False(t, there)
}

// A copy whose answer was lost is known also for a file without a time of its own (made by another tool).
func TestLostAnswerOfAFileWithoutTime(t *testing.T) {
	r, f := newRemote(t, "")
	f.SetNow(func() time.Time { return time.Now().UTC().Add(-time.Hour) }) // written an hour ago
	f.PutObject("a", []byte("A"), time.Time{})
	f.SetNow(func() time.Time { return time.Now().UTC() })
	f.LoseAnswer(gcstest.OpCopy, 1)
	_, err := r.Rename(t.Context(), "a", "b", false, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, f.Names())
}

// A file that was at the new name already isn't taken for a copy: a rename that doesn't replace is refused.
func TestNoReplaceOntoTheSameFile(t *testing.T) {
	r, f := newRemote(t, "")
	f.SetNow(func() time.Time { return time.Now().UTC().Add(-time.Hour) })
	at := time.Now().Add(-2 * time.Hour)
	f.PutObject("a", []byte("A"), at)
	f.PutObject("b", []byte("A"), at)
	f.SetNow(func() time.Time { return time.Now().UTC() })
	_, err := r.Rename(t.Context(), "a", "b", false, nil)
	var re *remote.Error
	require.ErrorAs(t, err, &re)
	require.Equal(t, remote.CodeExists, re.Code)
	require.Equal(t, []string{"a", "b"}, f.Names())
}

// An object "dir/" with content (another tool's) isn't deleted with the folder.
func TestRmdirKeepsDataInThePlaceholder(t *testing.T) {
	r, f := newRemote(t, "")
	f.PutObject("dir/", []byte("data"), time.Now())
	err := r.Remove(t.Context(), "dir", true)
	var re *remote.Error
	require.ErrorAs(t, err, &re)
	require.Equal(t, remote.CodeNotEmpty, re.Code)
	_, _, ok := f.Object("dir/")
	require.True(t, ok)
}

// A rewrite by somebody else with the same size and time isn't taken for the version this remote knows: the
// generation tells them apart, also when a Stat or List saw the new one first.
func TestRewriteWithTheSameSizeAndTimeIsAChange(t *testing.T) {
	r, f := newRemote(t, "")
	e, err := put(t, r, "f", "one", &remote.Expect{Absent: true})
	require.NoError(t, err)
	f.PutObject("f", []byte("ONE"), time.Unix(0, e.MTime))
	s, err := r.Stat(t.Context(), "f")
	require.NoError(t, err)
	require.Equal(t, *e, *s, "the cache can't tell them apart")
	_, err = put(t, r, "f", "mine", e.Expected())
	require.Equal(t, remote.CodeChanged, remote.Code(err))
	data, _, _ := f.Object("f")
	require.Equal(t, "ONE", string(data), "not overwritten")

	e2, err := put(t, r, "g", "two", &remote.Expect{Absent: true})
	require.NoError(t, err)
	f.PutObject("g", []byte("TWO"), time.Unix(0, e2.MTime))
	_, err = r.List(t.Context(), "")
	require.NoError(t, err)
	require.Equal(t, remote.CodeChanged, remote.Code(r.RemoveIf(t.Context(), "g", e2.Expected())))
	_, _, ok := f.Object("g")
	require.True(t, ok)

	// A version that this remote knows a generation of is compared by it: one that it never saw is a change, even if
	// the bucket has a file of that size and time now.
	_, err = put(t, r, "h", "three", &remote.Expect{Absent: true})
	require.NoError(t, err)
	at := time.Unix(1_900_000_000, 0)
	f.PutObject("h", []byte("four"), at)
	_, err = put(t, r, "h", "mine", &remote.Expect{Size: 4, MTime: at.UnixNano()})
	require.Equal(t, remote.CodeChanged, remote.Code(err))
	data, _, _ = f.Object("h")
	require.Equal(t, "four", string(data))
}

// failUploads breaks the connection of each chunk of a resumable upload.
type failUploads struct{}

func (failUploads) RoundTrip(rq *http.Request) (*http.Response, error) {
	if rq.Method == http.MethodPut && rq.URL.Query().Get("upload_id") != "" {
		return nil, errors.New("connection reset")
	}
	return http.DefaultTransport.RoundTrip(rq)
}

// The address of an upload session lets anybody who has it write the file: it is never logged or passed on.
func TestUploadSessionIsNotShown(t *testing.T) {
	f := gcstest.New(t)
	o := f.Options()
	o.HTTP, o.Attempts, o.Backoff = &http.Client{Transport: failUploads{}}, 1, time.Millisecond
	c, err := gcs.New(o)
	require.NoError(t, err)
	var logged bytes.Buffer
	r, err := New(Options{Client: c, CacheDir: t.TempDir(), UploadTries: 2,
		Log: slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	require.NoError(t, err)
	data := bytes.Repeat([]byte("x"), gcs.MaxPutSize+1)
	_, err = r.Put(t.Context(), "big", int64(len(data)), time.Now().UnixNano(), &remote.Expect{Absent: true}, bytes.NewReader(data))
	require.Error(t, err)
	require.Contains(t, logged.String(), "an upload broke off")
	require.NotContains(t, logged.String(), "upload_id")
	require.NotContains(t, err.Error(), "upload_id")
	require.ErrorIs(t, err, remote.ErrUnknown)
}

func TestSetTimeOfARewriteIsAChange(t *testing.T) {
	r, f := newRemote(t, "")
	e, err := put(t, r, "f", "one", &remote.Expect{Absent: true})
	require.NoError(t, err)
	f.PutObject("f", []byte("ONE"), time.Unix(0, e.MTime))
	_, err = r.SetTime(t.Context(), "f", time.Unix(2_000_000_000, 0).UnixNano(), e.Expected())
	require.Equal(t, remote.CodeChanged, remote.Code(err))
	s, err := r.Stat(t.Context(), "f")
	require.NoError(t, err)
	_, err = r.SetTime(t.Context(), "f", time.Unix(2_000_000_000, 0).UnixNano(), s.Expected())
	require.NoError(t, err, "the version found after the change")
}

func TestRedact(t *testing.T) {
	for _, msg := range []string{
		`Put "HTTPS://storage.example/upload/b/o?uploadType=resumable&upload_id=SECRET": reset`,
		`gcs: upload: a session address that isn't Google's: "/upload/b/o?name=x&upload_id=SECRET"`,
	} {
		err := redact(errors.New(msg))
		require.NotContains(t, err.Error(), "SECRET", msg)
	}
	plain := errors.New("no address")
	require.Same(t, plain, redact(plain))
}
