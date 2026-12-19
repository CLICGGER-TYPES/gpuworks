package app

import (
	"testing"
)

func TestEventStreamLeadershipWatchNotifyAndRewatch(t *testing.T) {
	var l eventStreamLeadership
	leading := true
	serving := func() bool { return leading }

	ch1, ok := l.watch(serving)
	if !ok {
		t.Fatal("watch while leading returned ok=false")
	}
	select {
	case <-ch1:
		t.Fatal("channel closed before leadership loss")
	default:
	}

	// Leadership lost: existing watchers wake immediately.
	leading = false
	l.notifyLost()
	select {
	case <-ch1:
	default:
		t.Fatal("channel still open after notifyLost")
	}

	// Requests arriving while not leading are refused at once.
	if ch, ok := l.watch(serving); ok {
		t.Fatal("watch while not leading returned ok=true")
	} else {
		select {
		case <-ch:
		default:
			t.Fatal("refused watch returned an open channel")
		}
	}

	// Leadership returns on the same business generation: new watchers get a fresh open channel.
	leading = true
	ch2, ok := l.watch(serving)
	if !ok {
		t.Fatal("watch after leadership returned gave ok=false")
	}
	select {
	case <-ch2:
		t.Fatal("fresh channel closed prematurely")
	default:
	}

	// Stopping the generation permanently closes active and future watches.
	l.stop()
	select {
	case <-ch2:
	default:
		t.Fatal("channel still open after stop")
	}
	if _, ok := l.watch(serving); ok {
		t.Fatal("watch after stop returned ok=true")
	}
}
