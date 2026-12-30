package front

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/useopendesk/opendesk/internal/helpdesk/imports/source"
)

// A first import of a large Front account runs for hours at Front's pace, and a run that
// stops (a restart, a deploy, Front not answering) would ask Front again for what it had
// already read. With Options.Copy set, what a conversation is made of (its messages,
// comments, inboxes, files and each email's raw headers) and a contact's notes are saved
// there as they are read, and a resumed run reads them from the copy instead. Everything
// else (the account, inboxes, teammates, counts, conversation lists, events) is always
// fetched fresh. The import service deletes the copy when the import ends.
//
// The copy only ever saves asking again: a failure to keep one reaches Options.Copy.Failed
// and never the import, and an entry that is not whole is a miss.

// Files are rw for the owner only.
const (
	copyFileMode = 0o600
	copyDirMode  = 0o700
)

// entry says what the <key>.body next to its <key>.json is.
type entry struct {
	URL string `json:"url"`
	// Accept is set for an answer that is not JSON (an email's raw copy).
	Accept      string `json:"accept,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size"`
}

// localCopy keeps successful answers in dir, up to limit bytes.
type localCopy struct {
	dir    string
	limit  int64
	failed func(error)

	size sync.Once
	used atomic.Int64
	// off once something could not be saved, or the copy is full: what it has is still read.
	off atomic.Bool
}

func newLocalCopy(o source.LocalCopy) *localCopy {
	return &localCopy{dir: o.Dir, limit: o.Limit, failed: o.Failed}
}

// stop ends saving, and says why once.
func (c *localCopy) stop(err error) {
	if !c.off.Swap(true) && c.failed != nil {
		c.failed(err)
	}
}

func (c *localCopy) paths(u, accept string) (meta, body string) {
	k := "GET " + u
	if accept != "" {
		k += "\nAccept: " + accept
	}
	sum := sha256.Sum256([]byte(k))
	name := hex.EncodeToString(sum[:])
	d := filepath.Join(c.dir, name[:2])
	return filepath.Join(d, name+".json"), filepath.Join(d, name+".body")
}

// open reads a saved answer; a missing or partly written one is a miss.
func (c *localCopy) open(u, accept string) (*os.File, entry, bool) {
	metaPath, bodyPath := c.paths(u, accept)
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, entry{}, false
	}
	var e entry
	if json.Unmarshal(raw, &e) != nil || e.URL != u || e.Accept != accept {
		return nil, entry{}, false
	}
	f, err := os.Open(bodyPath)
	if err != nil {
		return nil, entry{}, false
	}
	if info, err := f.Stat(); err != nil || info.Size() != e.Size {
		_ = f.Close()
		return nil, entry{}, false
	}
	return f, e, true
}

// createTemp makes a file only its owner can read (tests replace it with a full disk).
var createTemp = func(dir string) (tempFile, error) { return os.CreateTemp(dir, ".part-*") }

type tempFile interface {
	io.WriteCloser
	Name() string
}

// saving is one answer on its way into the copy. Its body is written first, then its
// entry, each under its name only once whole, so a crash leaves a miss.
type saving struct {
	c          *localCopy
	e          entry
	meta, body string
	tmp        tempFile
	n          int64
}

// begin starts saving the answer e describes; nil when nothing is saved any more.
func (c *localCopy) begin(e entry) *saving {
	if c.off.Load() {
		return nil
	}
	c.size.Do(func() {
		_ = filepath.WalkDir(c.dir, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if info, err := d.Info(); err == nil {
					c.used.Add(info.Size())
				}
			}
			return nil
		})
	})
	s := &saving{c: c, e: e}
	s.meta, s.body = c.paths(e.URL, e.Accept)
	err := os.MkdirAll(filepath.Dir(s.body), copyDirMode)
	if err == nil {
		s.tmp, err = createTemp(filepath.Dir(s.body))
	}
	if err != nil {
		c.stop(err)
		return nil
	}
	return s
}

// write adds to the body; false when the answer is not being saved any more.
func (s *saving) write(p []byte) bool {
	if s.c.used.Load()+s.n+int64(len(p)) > s.c.limit {
		s.discard()
		s.c.stop(source.ErrCopyFull)
		return false
	}
	n, err := s.tmp.Write(p)
	s.n += int64(n)
	if err != nil {
		s.discard()
		s.c.stop(err)
		return false
	}
	return true
}

func (s *saving) discard() {
	_ = s.tmp.Close()
	_ = os.Remove(s.tmp.Name())
}

func (s *saving) finish() {
	s.e.Size = s.n
	err := s.tmp.Close()
	if err == nil {
		err = os.Rename(s.tmp.Name(), s.body)
	}
	if err != nil {
		_ = os.Remove(s.tmp.Name())
		s.c.stop(err)
		return
	}
	raw, err := json.Marshal(s.e)
	if err == nil {
		err = writeFileAtomic(s.meta, raw)
	}
	if err != nil {
		_ = os.Remove(s.body)
		s.c.stop(err)
		return
	}
	s.c.used.Add(s.n + int64(len(raw)))
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := createTemp(filepath.Dir(path))
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// ── Files ──────────────────────────────────────────────────────────────────

// file is the file at link: from the copy, or from fetch, saved while it is read. A file
// is known by its link on Front's API, never by the short-lived storage link that
// redirects to, so a run that resumes later asks Front for a new one.
func (c *localCopy) file(link string, fetch func() (io.ReadCloser, error)) (io.ReadCloser, error) {
	if f, _, ok := c.open(link, ""); ok {
		return f, nil
	}
	rc, err := fetch()
	if err != nil {
		return nil, err
	}
	if s := c.begin(entry{URL: link}); s != nil {
		return &savedReader{ReadCloser: rc, s: s}, nil
	}
	return rc, nil
}

// savedReader saves what is read through it once it was read to its end.
type savedReader struct {
	io.ReadCloser
	s *saving
}

func (r *savedReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if r.s != nil && n > 0 && !r.s.write(p[:n]) {
		r.s = nil
	}
	if r.s != nil && err != nil {
		if errors.Is(err, io.EOF) {
			r.s.finish()
		} else {
			r.s.discard()
		}
		r.s = nil
	}
	return n, err
}

func (r *savedReader) Close() error {
	if r.s != nil {
		r.s.discard()
		r.s = nil
	}
	return r.ReadCloser.Close()
}

// ── API answers ────────────────────────────────────────────────────────────

// rawEmail is the Accept that asks Front for an email's raw copy.
const rawEmail = "message/rfc822"

var (
	partPath  = regexp.MustCompile(`^/conversations/[^/]+/(messages|comments|inboxes)$`)
	notesPath = regexp.MustCompile(`^/contacts/[^/]+/notes$`)
	rawPath   = regexp.MustCompile(`^/messages/msg_[^/]+$`)
)

// maxKept is the largest API answer held in memory to save it; a larger one passes through.
const maxKept = 32 << 20

// copyTransport answers what a conversation is made of from the copy, in front of the
// paced transport.
type copyTransport struct {
	c    *localCopy
	next http.RoundTripper
}

// headerRequest says r asks for an email's raw copy, to read its threading headers.
func headerRequest(r *http.Request) bool {
	return rawPath.MatchString(r.URL.Path) && strings.EqualFold(strings.TrimSpace(r.Header.Get("Accept")), rawEmail)
}

func (t *copyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	accept, p := "", r.URL.Path
	switch {
	case r.Method != http.MethodGet:
		return t.next.RoundTrip(r)
	case headerRequest(r):
		accept = rawEmail
	case !partPath.MatchString(p) && !notesPath.MatchString(p):
		return t.next.RoundTrip(r)
	}
	u := r.URL.String()
	if f, e, ok := t.c.open(u, accept); ok {
		h := http.Header{"Content-Length": {strconv.FormatInt(e.Size, 10)}}
		if e.ContentType != "" {
			h.Set("Content-Type", e.ContentType)
		}
		return &http.Response{Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: h, Body: f, ContentLength: e.Size, Request: r}, nil
	}
	resp, err := t.next.RoundTrip(r)
	// Only a whole, successful answer is kept: a refusal, a missing conversation or a
	// redirect is asked for again.
	if err != nil || resp.StatusCode != http.StatusOK || t.c.off.Load() {
		return resp, err
	}
	var data []byte
	if accept == rawEmail {
		// Only the header block is ever read; the rest can be a large attachment.
		data, err = headerBlock(resp.Body)
	} else {
		data, err = io.ReadAll(io.LimitReader(resp.Body, maxKept+1))
	}
	if err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	if len(data) > maxKept {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(data), resp.Body), resp.Body}
		return resp, nil
	}
	_ = resp.Body.Close()
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(data)), int64(len(data))
	if accept == "" && linksOn(data) {
		return resp, nil
	}
	if s := t.c.begin(entry{URL: u, Accept: accept, ContentType: resp.Header.Get("Content-Type")}); s != nil && s.write(data) {
		s.finish()
	}
	return resp, nil
}

// linksOn reports a listing page with a link to a next one. The link is Front's to expire,
// so such a page is read again rather than kept.
func linksOn(data []byte) bool {
	var l list[json.RawMessage]
	return json.Unmarshal(data, &l) != nil || l.next() != ""
}

// headerBlock reads an email up to and including the blank line that ends its headers, at
// most maxHeaderBytes.
func headerBlock(r io.Reader) ([]byte, error) {
	br := bufio.NewReader(io.LimitReader(r, maxHeaderBytes))
	var out bytes.Buffer
	for {
		line, err := br.ReadSlice('\n')
		out.Write(line)
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return out.Bytes(), nil
		case err != nil:
			return nil, err
		}
		if len(bytes.TrimRight(line, "\r\n")) == 0 {
			return out.Bytes(), nil
		}
	}
}
