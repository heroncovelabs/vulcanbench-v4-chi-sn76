package vbtest

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5/middleware"
)

// sinkRecorder embeds *httptest.ResponseRecorder (which supplies the
// http.ResponseWriter methods) and records every byte forwarded to the
// underlying writer in its own buffer. That gives the tests a stable view of
// the bytes that actually reached the client regardless of the recorder's
// internal representation.
type sinkRecorder struct {
	*httptest.ResponseRecorder
	sink bytes.Buffer
}

func newSinkRecorder() *sinkRecorder {
	return &sinkRecorder{ResponseRecorder: httptest.NewRecorder()}
}

func (s *sinkRecorder) Write(p []byte) (int, error) {
	s.sink.Write(p)
	return s.ResponseRecorder.Write(p)
}

// fancyRecorder additionally implements http.Hijacker and io.ReaderFrom, so
// middleware.NewWrapResponseWriter selects the "fancy" writer that implements
// io.ReaderFrom.
type fancyRecorder struct {
	*sinkRecorder
	// teeTrap, when set, is written to on every ReadFrom call regardless of
	// bytes read, so tests can observe whether the underlying fast path ran.
	teeTrap *bytes.Buffer
}

func newFancyRecorder() *fancyRecorder {
	return &fancyRecorder{sinkRecorder: newSinkRecorder()}
}

func (f *fancyRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, errors.New("hijack is not supported in tests")
}

func (f *fancyRecorder) ReadFrom(r io.Reader) (int64, error) {
	if f.teeTrap != nil {
		f.teeTrap.WriteString("underlying")
	}
	return io.Copy(&f.sink, r)
}

func (f *fancyRecorder) Write(p []byte) (int, error) {
	return f.sinkRecorder.Write(p)
}

// readerOnly hides any WriteTo method a wrapped reader may implement.
// io.Copy prefers a source's WriteTo over a destination's ReadFrom, so without
// this wrapper sources such as *strings.Reader would bypass the io.ReaderFrom
// path under test entirely.
type readerOnly struct {
	r io.Reader
}

func (r readerOnly) Read(p []byte) (int, error) { return r.r.Read(p) }

func discardSource(s string) io.Reader {
	return readerOnly{r: strings.NewReader(s)}
}

func TestFancyWriterImplementsReaderFrom(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)

	if _, ok := ww.(io.ReaderFrom); !ok {
		t.Fatalf("expected WrapResponseWriter to implement io.ReaderFrom, got %T", ww)
	}
}

func TestReadFromWithoutDiscardDeliversAndCountsOnce(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)
	ww.WriteHeader(http.StatusCreated)

	const body = "hello world"
	n, err := io.Copy(ww, discardSource(body))
	if err != nil {
		t.Fatalf("io.Copy: unexpected error: %v", err)
	}
	if n != int64(len(body)) {
		t.Fatalf("io.Copy returned n=%d, want %d", n, len(body))
	}
	if got := rec.sink.String(); got != body {
		t.Fatalf("underlying writer received %q, want %q", got, body)
	}
	if got := ww.BytesWritten(); got != len(body) {
		t.Fatalf("BytesWritten() = %d, want %d", got, len(body))
	}
	if got := ww.Status(); got != http.StatusCreated {
		t.Fatalf("Status() = %d, want %d", got, http.StatusCreated)
	}
}

func TestReadFromWithoutDiscardSetsDefaultStatus(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)

	const body = "plain copy"
	n, err := io.Copy(ww, discardSource(body))
	if err != nil {
		t.Fatalf("io.Copy: unexpected error: %v", err)
	}
	if n != int64(len(body)) {
		t.Fatalf("io.Copy returned n=%d, want %d", n, len(body))
	}
	if got := rec.sink.String(); got != body {
		t.Fatalf("underlying writer received %q, want %q", got, body)
	}
	if got := ww.Status(); got != http.StatusOK {
		t.Fatalf("Status() = %d, want %d", got, http.StatusOK)
	}
	if got := ww.BytesWritten(); got != len(body) {
		t.Fatalf("BytesWritten() = %d, want %d", got, len(body))
	}
}

func TestReadFromWithDiscardSuppressesBodyAndCountsBytes(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)
	ww.WriteHeader(http.StatusOK)

	ww.Discard()

	const first = "hello world"
	n, err := io.Copy(ww, discardSource(first))
	if err != nil {
		t.Fatalf("first io.Copy: unexpected error: %v", err)
	}
	if n != int64(len(first)) {
		t.Fatalf("first io.Copy returned n=%d, want %d", n, len(first))
	}
	if got := rec.sink.String(); got != "" {
		t.Fatalf("underlying writer received %q after Discard(), want empty", got)
	}
	if got := ww.BytesWritten(); got != len(first) {
		t.Fatalf("BytesWritten() after first copy = %d, want %d", got, len(first))
	}

	// Repeated copies after Discard() stay suppressed while still counted.
	const second = "more bytes"
	n, err = io.Copy(ww, discardSource(second))
	if err != nil {
		t.Fatalf("second io.Copy: unexpected error: %v", err)
	}
	if n != int64(len(second)) {
		t.Fatalf("second io.Copy returned n=%d, want %d", n, len(second))
	}
	if got := rec.sink.String(); got != "" {
		t.Fatalf("underlying writer received %q after repeated Discard() copy, want empty", got)
	}
	if got := ww.BytesWritten(); got != len(first)+len(second) {
		t.Fatalf("BytesWritten() after second copy = %d, want %d", got, len(first)+len(second))
	}
	if got := ww.Status(); got != http.StatusOK {
		t.Fatalf("Status() = %d, want %d", got, http.StatusOK)
	}
}

func TestReadFromAfterDiscardInterleavedWithWrite(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)

	ww.Discard()

	if _, err := ww.Write([]byte("aaa")); err != nil {
		t.Fatalf("Write before copy: unexpected error: %v", err)
	}
	n, err := io.Copy(ww, discardSource("bbbb"))
	if err != nil {
		t.Fatalf("io.Copy: unexpected error: %v", err)
	}
	if n != 4 {
		t.Fatalf("io.Copy returned n=%d, want 4", n)
	}
	if _, err := ww.Write([]byte("cc")); err != nil {
		t.Fatalf("Write after copy: unexpected error: %v", err)
	}

	if got := rec.sink.String(); got != "" {
		t.Fatalf("underlying writer received %q, want empty", got)
	}
	if got := ww.BytesWritten(); got != 9 {
		t.Fatalf("BytesWritten() = %d, want 9", got)
	}
}

func TestReadFromEmptySourceWithoutTeeOrDiscardUsesFastPath(t *testing.T) {
	rec := newFancyRecorder()
	trap := &bytes.Buffer{}
	rec.teeTrap = trap
	ww := middleware.NewWrapResponseWriter(rec, 1)

	n, err := io.Copy(ww, discardSource(""))
	if err != nil {
		t.Fatalf("io.Copy: unexpected error: %v", err)
	}
	if n != 0 {
		t.Fatalf("io.Copy returned n=%d, want 0", n)
	}
	if trap.Len() == 0 {
		t.Fatalf("expected the underlying io.ReaderFrom fast path to be used without tee or discard")
	}
	if got := rec.sink.String(); got != "" {
		t.Fatalf("underlying writer received %q, want empty", got)
	}
	if got := ww.BytesWritten(); got != 0 {
		t.Fatalf("BytesWritten() = %d, want 0", got)
	}

	// Once Discard() is set, even an empty source must not reach the
	// underlying io.ReaderFrom, while the byte count stays unaffected.
	trap.Reset()
	ww.Discard()
	n, err = io.Copy(ww, discardSource(""))
	if err != nil {
		t.Fatalf("io.Copy after Discard: unexpected error: %v", err)
	}
	if n != 0 {
		t.Fatalf("io.Copy after Discard returned n=%d, want 0", n)
	}
	if trap.Len() != 0 {
		t.Fatalf("underlying io.ReaderFrom ran on an empty discarded source")
	}
	if got := ww.BytesWritten(); got != 0 {
		t.Fatalf("BytesWritten() after Discard = %d, want 0", got)
	}
}

func TestReadFromWithTeeAndDiscardWritesTeeOnly(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)
	var tee bytes.Buffer
	ww.Tee(&tee)
	ww.Discard()

	const body = "tee me once"
	n, err := io.Copy(ww, discardSource(body))
	if err != nil {
		t.Fatalf("io.Copy: unexpected error: %v", err)
	}
	if n != int64(len(body)) {
		t.Fatalf("io.Copy returned n=%d, want %d", n, len(body))
	}
	if got := rec.sink.String(); got != "" {
		t.Fatalf("underlying writer received %q while discarded, want empty", got)
	}
	if got := tee.String(); got != body {
		t.Fatalf("tee received %q, want %q", got, body)
	}
	if got := ww.BytesWritten(); got != len(body) {
		t.Fatalf("BytesWritten() = %d, want %d (must not double-count)", got, len(body))
	}
}

func TestReadFromWithTeeWithoutDiscardWritesBoth(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)
	var tee bytes.Buffer
	ww.Tee(&tee)

	const body = "tee and client"
	n, err := io.Copy(ww, discardSource(body))
	if err != nil {
		t.Fatalf("io.Copy: unexpected error: %v", err)
	}
	if n != int64(len(body)) {
		t.Fatalf("io.Copy returned n=%d, want %d", n, len(body))
	}
	if got := rec.sink.String(); got != body {
		t.Fatalf("underlying writer received %q, want %q", got, body)
	}
	if got := tee.String(); got != body {
		t.Fatalf("tee received %q, want %q", got, body)
	}
	if got := ww.BytesWritten(); got != len(body) {
		t.Fatalf("BytesWritten() = %d, want %d (must not double-count)", got, len(body))
	}
}

func TestReadFromWithoutDiscardThenDiscard(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)

	const before = "before"
	if _, err := io.Copy(ww, discardSource(before)); err != nil {
		t.Fatalf("first io.Copy: unexpected error: %v", err)
	}
	if got := rec.sink.String(); got != before {
		t.Fatalf("underlying writer received %q, want %q", got, before)
	}

	ww.Discard()

	const after = "after"
	n, err := io.Copy(ww, discardSource(after))
	if err != nil {
		t.Fatalf("second io.Copy: unexpected error: %v", err)
	}
	if n != int64(len(after)) {
		t.Fatalf("second io.Copy returned n=%d, want %d", n, len(after))
	}
	if got := rec.sink.String(); got != before {
		t.Fatalf("underlying writer received %q after Discard(), want %q", got, before)
	}
	if got := ww.BytesWritten(); got != len(before)+len(after) {
		t.Fatalf("BytesWritten() = %d, want %d", got, len(before)+len(after))
	}
}

func TestReadFromThroughHTTPHandlerPath(t *testing.T) {
	rec := newFancyRecorder()
	ww := middleware.NewWrapResponseWriter(rec, 1)
	ww.Discard()

	const body = "from handler"
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(ww, discardSource(body)); err != nil {
			t.Errorf("io.Copy: unexpected error: %v", err)
		}
	})
	h.ServeHTTP(ww, httptest.NewRequest(http.MethodGet, "/", nil))

	if got := rec.sink.String(); got != "" {
		t.Fatalf("underlying writer received %q while discarded handler wrote, want empty", got)
	}
	if got := ww.BytesWritten(); got != len(body) {
		t.Fatalf("BytesWritten() = %d, want %d", got, len(body))
	}
	if got := ww.Status(); got != http.StatusOK {
		t.Fatalf("Status() = %d, want %d", got, http.StatusOK)
	}
}
