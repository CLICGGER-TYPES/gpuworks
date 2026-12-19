package hub

import (
	"context"
	"io"
	"sync"

	yamux "github.com/libp2p/go-yamux/v5"
)

// relaySplice joins an accepted stream to one opened on the other side. Each
// direction's end of data is passed on as a half close; an error, or the end
// of the session the stream belongs to, resets both. Closing gone interrupts
// opening the peer stream as well as the active pump so relay teardown never
// waits out relayOpenTimeout.
func relaySplice(from *yamux.Stream, open func(context.Context) (*yamux.Stream, error), gone <-chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), relayOpenTimeout)
	stopOpen := make(chan struct{})
	go func() {
		select {
		case <-gone:
			cancel()
		case <-stopOpen:
		}
	}()
	to, err := open(ctx)
	close(stopOpen)
	cancel()
	if err != nil {
		_ = from.Reset()
		return
	}
	finished := make(chan struct{})
	go func() {
		select {
		case <-gone:
			_ = from.Reset()
			_ = to.Reset()
		case <-finished:
		}
	}()
	var both sync.WaitGroup
	pass := func(dst, src *yamux.Stream) {
		defer both.Done()
		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Reset()
			_ = src.Reset()
			return
		}
		_ = dst.CloseWrite()
	}
	both.Add(2)
	go pass(to, from)
	go pass(from, to)
	both.Wait()
	close(finished)
	_ = from.Close()
	_ = to.Close()
}
