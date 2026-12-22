package materials

import "time"

func (t ProofTiming) Window() time.Duration           { return t.window() }
func (t ProofTiming) UnconfirmedLimit() time.Duration { return t.unconfirmedLimit() }
func (t ProofTiming) ReadBound() time.Duration        { return t.readBound() }
func (t ProofTiming) Margin() time.Duration           { return t.margin() }
func (t ProofTiming) Cadence() time.Duration          { return t.cadence() }
func (t ProofTiming) Interval() time.Duration         { return t.interval }
func (t ProofTiming) SlowRenewal() time.Duration      { return t.slowRenewal }
func (t ProofTiming) Reserve() time.Duration          { return t.reserve() }
