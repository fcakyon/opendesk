package front

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/useopendesk/opendesk/internal/helpdesk/imports/source"
)

// All fixtures are made up.

// withCopy is a Front source on f's server that keeps its local copy in dir.
func withCopy(t *testing.T, f *fake, dir string) *front {
	t.Helper()
	return copying(t, f.url, source.LocalCopy{Dir: dir, Limit: 1 << 20, Failed: func(err error) { t.Errorf("copy: %v", err) }})
}

func copying(t *testing.T, base string, c source.LocalCopy) *front {
	t.Helper()
	s, err := New(source.Credentials{"token": fixtureCred}, source.Options{Dev: true, BaseURL: base, Copy: c})
	if err != nil {
		t.Fatal(err)
	}
	return s.(*front)
}

// firstRun reads what an import's first run reads of cnv_1, and returns it in short.
func firstRun(t *testing.T, s *front, f *fake) string {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	tk := firstTicket(t, s)
	if err := s.Load(ctx, &tk); err != nil {
		t.Fatal(err)
	}
	th, err := s.Threading(ctx, "msg_1")
	if err != nil {
		t.Fatal(err)
	}
	rc, err := s.Download(ctx, source.Attachment{URL: f.url + "/messages/msg_2/download/fil_2r"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	file, _ := io.ReadAll(rc)
	var msgs []string
	for _, m := range tk.Messages {
		msgs = append(msgs, m.ID+":"+m.Text)
	}
	return fmt.Sprint(tk.ID, msgs, th.MessageID, string(file))
}

func (f *fake) hitsOf(paths ...string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range paths {
		n += f.hits[p]
	}
	return n
}

// What a conversation is made of comes from the copy on a resumed run; the account is
// still asked for.
func TestCopyAnswersAResumedRun(t *testing.T) {
	f, _ := setup(t)
	dir := t.TempDir()
	first := firstRun(t, withCopy(t, f, dir), f)

	parts := []string{"/conversations/cnv_1/comments", "/conversations/cnv_1/inboxes", "/messages/msg_1", "/messages/msg_2/download/fil_2r"}
	fresh := []string{"/me", "/inboxes/inb_a/conversations"}
	read, me := f.hitsOf(parts...), f.hitsOf(fresh...)
	messages := f.hitsOf("/conversations/cnv_1/messages")
	if read == 0 {
		t.Fatal("the first run read nothing from Front")
	}
	again := firstRun(t, withCopy(t, f, dir), f)
	if again != first {
		t.Errorf("resumed run read %s\nfirst run read  %s", again, first)
	}
	if n := f.hitsOf(parts...); n != read {
		t.Errorf("resumed run asked Front again: %d requests, then %d", read, n)
	}
	if n := f.hitsOf(fresh...); n != 2*me {
		t.Errorf("resumed run read the account and the conversation list %d times, want %d", n-me, me)
	}
	// A page that links on to a next one is read again, for a link that still works.
	if n := f.hitsOf("/conversations/cnv_1/messages") - messages; messages != 2 || n != 1 {
		t.Errorf("message pages asked for: %d, then %d", messages, n)
	}

	// Only the owner can read the copy, and an email keeps only its headers.
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm() != copyFileMode {
			t.Errorf("%s is %v", p, info.Mode().Perm())
		}
		b, err := os.ReadFile(p)
		if err == nil && strings.Contains(string(b), "Message-ID: <a1.bob@mail.example>") && strings.Contains(string(b), "\r\n\r\nIt broke") {
			t.Errorf("%s keeps the email's body", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A refusal is not kept: the next ask goes to Front.
func TestCopyKeepsNoRefusal(t *testing.T) {
	f, _ := setup(t)
	s := withCopy(t, f, t.TempDir())
	f.rawLimited = true
	if _, err := s.Threading(context.Background(), "msg_1"); err == nil {
		t.Fatal("a rate limit was not passed on")
	}
	f.mu.Lock()
	f.rawLimited = false
	f.mu.Unlock()
	if _, err := s.Threading(context.Background(), "msg_1"); err != nil {
		t.Fatalf("after the rate limit: %v", err)
	}
	if _, err := s.Threading(context.Background(), "msg_1"); err != nil {
		t.Fatal(err)
	}
	if n := f.hitsOf("/messages/msg_1"); n != 2 {
		t.Errorf("Front was asked %d times, want 2 (the refusal, then once)", n)
	}
}

// A half-written entry is a miss.
func TestCopyRereadsABrokenEntry(t *testing.T) {
	f, _ := setup(t)
	dir := t.TempDir()
	if _, err := withCopy(t, f, dir).Threading(context.Background(), "msg_1"); err != nil {
		t.Fatal(err)
	}
	metas, _ := filepath.Glob(filepath.Join(dir, "*", "*.json"))
	if len(metas) != 1 {
		t.Fatalf("entries = %v", metas)
	}
	for i, broken := range []struct{ path, data string }{
		{metas[0], `{"url":`},
		{strings.TrimSuffix(metas[0], ".json") + ".body", "From: "},
	} {
		if err := os.WriteFile(broken.path, []byte(broken.data), copyFileMode); err != nil {
			t.Fatal(err)
		}
		th, err := withCopy(t, f, dir).Threading(context.Background(), "msg_1")
		if err != nil || th.MessageID != "<a1.bob@mail.example>" {
			t.Fatalf("threading = %+v, %v", th, err)
		}
		if n := f.hitsOf("/messages/msg_1"); n != i+2 {
			t.Errorf("Front was asked %d times, want %d", n, i+2)
		}
	}
}

// Front answers a file link with a short-lived storage link. The file is kept under Front's
// link, and one that was not read to its end is asked for again, with a new storage link.
func TestCopyKeepsFilesNotStorageLinks(t *testing.T) {
	setup(t)
	var live atomic.Int32
	var asked, served int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/storage" {
			if r.URL.Query().Get("sig") != fmt.Sprint(live.Load()) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			served++
			_, _ = io.WriteString(w, "png bytes")
			return
		}
		asked++
		w.Header().Set("Location", fmt.Sprintf("/storage?sig=%d", live.Load()))
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	dir := t.TempDir()
	run := func() *front { return copying(t, srv.URL, source.LocalCopy{Dir: dir, Limit: 1 << 20}) }
	file := source.Attachment{URL: srv.URL + "/messages/msg_2/download/fil_2r"}
	ctx := context.Background()

	// A run that stops part way through the file.
	rc, err := run().Download(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadFull(rc, make([]byte, 3))
	_ = rc.Close()

	for i := range 2 {
		live.Add(1) // the earlier storage link has expired
		rc, err := run().Download(ctx, file)
		if err != nil {
			t.Fatalf("resumed run %d: %v", i, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(b) != "png bytes" {
			t.Fatalf("resumed run %d read %q, %v", i, b, err)
		}
	}
	if asked != 2 || served != 2 {
		t.Errorf("Front asked %d times and the file served %d times, want 2 and 2", asked, served)
	}
}

// fullDisk is a file that takes room bytes, then no more.
type fullDisk struct {
	*os.File
	room int
}

func (f *fullDisk) Write(p []byte) (int, error) {
	if len(p) > f.room {
		n, _ := f.File.Write(p[:f.room])
		f.room = 0
		return n, &os.PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSPC}
	}
	f.room -= len(p)
	return f.File.Write(p)
}

// A disk that takes nothing more, and a copy at its limit, never reach the import: it reads
// the same, and hears once why nothing more is kept.
func TestCopyTroubleNeverStopsReading(t *testing.T) {
	f, plain := setup(t)
	want := firstRun(t, plain, f)
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	disk := func(room int) func(string) (tempFile, error) {
		return func(dir string) (tempFile, error) {
			f, err := os.CreateTemp(dir, ".part-*")
			return &fullDisk{f, room}, err
		}
	}
	for name, c := range map[string]struct {
		dir   string
		limit int64
		temp  func(string) (tempFile, error)
		want  error
	}{
		"unwritable":         {dir: filepath.Join(notADir, "copy"), limit: 1 << 20, want: syscall.ENOTDIR},
		"full disk":          {limit: 1 << 20, temp: disk(0), want: syscall.ENOSPC},
		"full part way":      {limit: 1 << 20, temp: disk(5), want: syscall.ENOSPC},
		"at its size limit":  {limit: 200, want: source.ErrCopyFull},
		"no room for a byte": {limit: 1, want: source.ErrCopyFull},
	} {
		t.Run(name, func(t *testing.T) {
			if c.dir == "" {
				c.dir = t.TempDir()
			}
			if c.temp != nil {
				old := createTemp
				createTemp = c.temp
				defer func() { createTemp = old }()
			}
			var told []error
			s := copying(t, f.url, source.LocalCopy{Dir: c.dir, Limit: c.limit, Failed: func(err error) { told = append(told, err) }})
			if got := firstRun(t, s, f); got != want {
				t.Errorf("read %s\nwant %s", got, want)
			}
			if len(told) != 1 || !errors.Is(told[0], c.want) {
				t.Errorf("told %v, want %v once", told, c.want)
			}
			var size int64
			_ = filepath.WalkDir(c.dir, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					info, _ := d.Info()
					size += info.Size()
					if strings.HasPrefix(d.Name(), ".part-") {
						t.Errorf("left %s behind", d.Name())
					}
				}
				return nil
			})
			// An entry's few words about its body may pass the limit, never a body.
			if size > c.limit+512 {
				t.Errorf("the copy holds %d bytes, limit %d", size, c.limit)
			}
		})
	}
}
