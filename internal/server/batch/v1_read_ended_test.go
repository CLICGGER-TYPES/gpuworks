package batch

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type readEndedWriter struct {
	http.ResponseWriter
	ended bool
}

func (w *readEndedWriter) NoteServerEndedRead()        { w.ended = true }
func (w *readEndedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type plainWrapper struct{ http.ResponseWriter }

func (w plainWrapper) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// A refused upload whose drain the server ended itself tells every writer
// that records it, through wrappers between them, so the access log does not
// take the context net/http canceled with that read for a client that left.
func TestNoteServerEndedReadReachesEveryWriterThatRecordsIt(t *testing.T) {
	inner := &readEndedWriter{ResponseWriter: httptest.NewRecorder()}
	outer := &readEndedWriter{ResponseWriter: plainWrapper{inner}}
	noteServerEndedRead(outer)
	if !outer.ended || !inner.ended {
		t.Fatalf("outer=%v inner=%v, want both noted", outer.ended, inner.ended)
	}
	noteServerEndedRead(httptest.NewRecorder()) // a chain with no such writer is fine
}
