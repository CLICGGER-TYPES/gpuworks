package rollup

import (
	"math"
	"time"
)

// CardTimeKey is one row of the metered card time (ADR 0103 decision 1): an
// hour, the tenant and owner account of the deployment that held the cards
// at the sample, the deployment and the cards' model.
type CardTimeKey struct {
	HourMS         int64
	TenantID       uint
	OwnerAccountID uint
	DeploymentID   uint
	GPUModel       string
}

// CardTime is the cards a deployment held, in integers: integer sums do not
// depend on their order, so every copy and re-read of a span agrees to the
// unit, which the float sums of GPUTime do not.
type CardTime struct {
	// CardMS weighs a dGPU slice by its share of the card's memory: each
	// sample adds the share times the interval, rounded to the millisecond.
	CardMS int64
	// WholeCardSeconds counts every held card whole.
	WholeCardSeconds int64
	// InstanceSeconds counts each instance once, under its first card's
	// model.
	InstanceSeconds int64
}

// Add adds o to c.
func (c *CardTime) Add(o CardTime) {
	c.CardMS += o.CardMS
	c.WholeCardSeconds += o.WholeCardSeconds
	c.InstanceSeconds += o.InstanceSeconds
}

// CardHolding is an instance that held cards at a sample, with the owner of
// its deployment then.
type CardHolding struct {
	TenantID       uint
	OwnerAccountID uint
	DeploymentID   uint
	Cards          []HeldCard
}

// CardTimeSample is one sample of the held cards: the hour it counts in and
// a row per key. A sample with no held card has no row and still counts as
// a sample: the hour was observed, and nothing was held.
type CardTimeSample struct {
	HourMS int64
	Rows   map[CardTimeKey]CardTime
}

// SampleCardTime counts what was held at `at` as held for interval, the
// same measure as GPUTimes.Sample in integers. A holding without a tenant
// (its deployment was gone by the time it was read) or without a card is
// not counted. interval is whole seconds.
func SampleCardTime(at time.Time, interval time.Duration, holdings []CardHolding) CardTimeSample {
	out := CardTimeSample{HourMS: HourMS(at), Rows: map[CardTimeKey]CardTime{}}
	ms := interval.Milliseconds()
	seconds := int64(interval / time.Second)
	for _, h := range holdings {
		if h.TenantID == 0 || len(h.Cards) == 0 {
			continue
		}
		for i, c := range h.Cards {
			key := CardTimeKey{HourMS: out.HourMS, TenantID: h.TenantID, OwnerAccountID: h.OwnerAccountID, DeploymentID: h.DeploymentID, GPUModel: c.Model}
			row := out.Rows[key]
			row.CardMS += int64(math.Round(min(max(c.Share, 0), 1) * float64(ms)))
			row.WholeCardSeconds += seconds
			if i == 0 {
				row.InstanceSeconds += seconds
			}
			out.Rows[key] = row
		}
	}
	return out
}
