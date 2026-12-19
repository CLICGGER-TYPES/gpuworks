package cluster

import "context"

// SetSampleObserver registers a callback invoked after every headroom sample
// (and after SetHeadroomForTest) so subordinate storage consumers such as
// obs-replicas/ can pause, evict, or emergency-shed immediately on level
// transitions (ADR 0155 decision 4).
func (c *HeadroomCoordinator) SetSampleObserver(fn func(context.Context, StorageHeadroom)) {
	if c == nil {
		return
	}
	if fn == nil {
		c.onSample.Store(nil)
		return
	}
	c.onSample.Store(&fn)
}

func (c *HeadroomCoordinator) notifySample(ctx context.Context, cur StorageHeadroom) {
	if c == nil || !cur.Valid() {
		return
	}
	if fn := c.onSample.Load(); fn != nil && *fn != nil {
		(*fn)(ctx, cur)
	}
}
