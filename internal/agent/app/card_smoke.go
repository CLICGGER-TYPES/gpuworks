package app

import (
	"context"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/gpu/cardsmoke"
	"gpuworks.ai/gpuworks/internal/proto"
)

// Whether each of this node's cards can actually run work, asked by trying
// it, and folded into what the node reports about that card.
//
// This lives in the assembly layer because it is where the pieces meet: the
// prober says which cards exist, the engine says which are serving, and the
// vendor's own runtime check says whether a card answers. None of those
// three knows about the others.

// startCardSmoke runs the periodic per-card runtime check on vendors with a
// host runtime check. Other vendors keep the verdict their CLI gave them.
func (c *nodeCards) startCardSmoke(ctx context.Context) {
	prober := c.deps.prober()
	if prober == nil {
		return
	}
	check, ok := c.cardRuntimeCheck(prober.Vendor())
	if !ok {
		return
	}
	// Hermetic probers describe cards that do not exist; asking the host's
	// own runtime about them would test the host, not the fixture.
	if gpu.IsSynthetic(prober) {
		return
	}
	runner := cardsmoke.New(cardsmoke.Config{
		Cards: func(ctx context.Context) []cardsmoke.Card { return c.smokeCards(ctx, check) },
		Try:   cardSmokeAttempt(check),
		Busy: func(card cardsmoke.Card) bool {
			ours, _, _ := c.cardsInUse()
			return ours[card.Ident] > 0
		},
		Foreign: func(card cardsmoke.Card) bool { return c.occupancy.foreign(card.Ident) },
		// Until the control plane says what this node runs, no card can be
		// told apart from one that is serving, and creating a context on a
		// card that is serving can disturb it. That is the whole round's
		// answer rather than each card's, so the round is retried once
		// instead of leaving every card on the vendor tool's verdict for
		// an interval.
		Deferred: func() string {
			if _, _, known := c.cardsInUse(); known {
				return ""
			}
			return "what this node runs is not known yet; the runtime check waits for the control plane"
		},
		Unavailable: func() string { return smokeUnavailable(check) },
		Timeout:     check.Timeout,
		ReapGrace:   check.ReapGrace,
		Interval:    accelerator.RuntimeCheckPeriod,
	})
	if eng := c.deps.engine(); eng != nil {
		eng.SetCardGate(runner.WaitIdle)
	}
	c.smoke.Store(&cardSmokeRun{runner: runner, ctx: ctx})
	go runner.Run(ctx)
}

// cardSmokeRun is the started runtime check together with the lifetime it
// runs for, so a check asked for outside the schedule ends when the agent
// does. The two are published as one: a reader never sees the runner without
// its lifetime.
type cardSmokeRun struct {
	runner *cardsmoke.Runner
	ctx    context.Context
}

// runnerOrNil is the check's runner, nil where no check runs. Begin, Record,
// Touched, CheckCard and CheckCardBudget do nothing on a nil runner, so their
// callers need not guard.
func (s *cardSmokeRun) runnerOrNil() *cardsmoke.Runner {
	if s == nil {
		return nil
	}
	return s.runner
}

// cardSmokeAttempt translates a runtime that never reached the card into the
// scheduler's host-level inconclusive answer, and a check that spent all its
// time waiting for another one's turn into the scheduler's queued one.
func cardSmokeAttempt(check gpu.HostRuntimeCheck) func(context.Context, cardsmoke.Card) error {
	return func(ctx context.Context, card cardsmoke.Card) error {
		err := check.Try(ctx, card.Visible)
		if reason := gpu.HostRuntimeUnavailable(err); reason != "" {
			return cardsmoke.Inconclusive(reason)
		}
		if gpu.RuntimeCheckQueued(err) {
			return cardsmoke.Queued("another runtime check on this node held the driver for all the time this one had: " + err.Error())
		}
		return err
	}
}

// smokeCards lists only this node's own cards that the vendor check can name
// without risking another card.
func (c *nodeCards) smokeCards(ctx context.Context, check gpu.HostRuntimeCheck) []cardsmoke.Card {
	gpus, err := c.deps.prober().Probe(ctx)
	if err != nil && len(gpus) == 0 {
		return nil
	}
	cards := make([]cardsmoke.Card, 0, len(gpus))
	for _, g := range gpus {
		if !accelerator.CardUsable(g.Ownership) {
			continue
		}
		visible, named := check.Visible(g)
		if !named {
			continue
		}
		if ident := accelerator.CardIdent(g.UUID, g.PCIeBDF); ident != "" {
			cards = append(cards, cardsmoke.Card{Ident: ident, Visible: visible})
		}
	}
	return cards
}

// smokeUnavailable says why no card can be tried right now, or "". A driver
// that is not answering would make every attempt queue on the same lock,
// and a host without the vendor runtime cannot run the check at all.
func smokeUnavailable(check gpu.HostRuntimeCheck) string {
	if gpu.VendorCLISlow(check.CLI) {
		return "the accelerator driver is not answering; the runtime check waits for it"
	}
	return check.Prerequisite()
}

// CardHealthFindings folds this agent's own verdicts into the cards it is
// about to report. The probe states what the vendor tool says about a card;
// this adds what trying the card said, and the more severe of the two is
// what the card carries (accelerator.MostSevereHealth), because a card the
// tool calls healthy and the runtime cannot use is not healthy.
func (n *NodeRuntime) CardHealthFindings(ctx context.Context, gpus []proto.GPUInfo, probeOK bool) {
	n.cardWork().cardHealthFindings(ctx, gpus, probeOK)
}

func (c *nodeCards) cardHealthFindings(ctx context.Context, gpus []proto.GPUInfo, probeOK bool) {
	now := c.checks.clock()
	round := checkRound{}
	c.vendorChecks(gpus, probeOK, now, round)
	if probeOK {
		// Every vendor's, whether or not it can list processes: the
		// runtime check asks which cards are ours too (cardsInUse).
		c.occupancy.learnCards(gpus)
	}
	c.applyForeignProcesses(ctx, gpus, probeOK)
	c.occupancyChecks(gpus, now, round)
	prober := c.deps.prober()
	// Cards that exist only in a fixture have no PCIe path on this host.
	if !gpu.IsSynthetic(prober) {
		pcie := c.applyPCIeFindings(gpus, c.cardsBusy(), c.runtimeCheckPassedSince)
		xid := c.applyXidFindings(gpus, c.runtimeCheckPassedSince)
		nvlink := c.applyNVLinkFindings(ctx, gpus)
		hardwareChecks(pcie, xid, nvlink, now, round)
	}
	c.applyRuntimeFindings(gpus)
	c.runtimeChecks(gpus, now, round)
	if !gpu.IsSynthetic(prober) {
		c.peerMemoryChecks(gpus, now, round)
	}
	c.finishChecks(gpus, now, round, probeOK)
}

// applyRuntimeFindings marks the cards the runtime check last failed on.
func (c *nodeCards) applyRuntimeFindings(gpus []proto.GPUInfo) {
	smoke := c.smoke.Load()
	if smoke == nil {
		return
	}
	outcomes := smoke.runner.Outcomes()
	if len(outcomes) == 0 {
		return
	}
	for i := range gpus {
		card := &gpus[i]
		if !accelerator.CardUsable(card.Ownership) {
			// Tried while it was this node's and since lent to a virtual
			// machine or let go: what it answered then is not this node's
			// to state about it now.
			continue
		}
		outcome, ok := outcomes[accelerator.CardIdent(card.UUID, card.PCIeBDF)]
		if !ok || outcome.OK {
			// Never tried, or tried and fine: the card keeps the verdict
			// the vendor tool gave it. A check that did not run must not
			// read as a card that failed.
			continue
		}
		// The order of findings says which one an operator needs to read
		// (accelerator.healthSeverity): this one outranks anything that
		// would leave the card looking schedulable, and yields to a vendor
		// finding that names why the card is unusable rather than that it
		// is.
		if accelerator.MostSevereHealth(card.HealthCode, accelerator.HealthRuntimeUnusable) != accelerator.HealthRuntimeUnusable {
			continue
		}
		evidence := append(runtimeUnusableEvidence(outcome.At, outcome.Detail), runtimeAttemptEvidence(outcome)...)
		gpu.SetCardFinding(card, accelerator.HealthRuntimeUnusable, evidence)
	}
}

// runtimeUnusableEvidence is what a RUNTIME_UNUSABLE finding carries, however
// the failed attempt came about (the periodic check or Doctor).
func runtimeUnusableEvidence(at time.Time, detail string) []accelerator.HealthField {
	return []accelerator.HealthField{
		{Name: "Runtime Check", Value: "failed"},
		{Name: "Checked At", Value: at.UTC().Format("2006-01-02 15:04:05Z")},
		{Name: "Detail", Value: strings.TrimSpace(detail)},
	}
}

// runtimeAttemptEvidence is how the runtime check's last answer came about:
// how long it took and, when the first attempt timed out and the card was
// checked once more with a wider budget (cardsmoke.Recheck), both budgets. It
// is what tells a card that is slow to answer from one whose driver refuses
// it: a refusal comes back in about a second, without a re-check.
func runtimeAttemptEvidence(outcome cardsmoke.Outcome) []accelerator.HealthField {
	var fields []accelerator.HealthField
	if outcome.Duration > 0 {
		fields = append(fields, accelerator.HealthField{Name: "Took", Value: outcome.Duration.Round(time.Millisecond).String()})
	}
	if outcome.Recheck.Made() {
		fields = append(fields,
			accelerator.HealthField{Name: "Timeout", Value: outcome.Recheck.FirstTimeout.String()},
			accelerator.HealthField{Name: "Recheck Timeout", Value: outcome.Recheck.Timeout.String()})
	}
	return fields
}

// recheckCardsAfterStartFailure asks the runtime about the cards an instance
// just failed on.
//
// A periodic round leaves a card an instance holds alone, because asking a
// card that is serving can disturb it. An instance that could not start is not
// serving, and the card it failed on would otherwise keep the vendor tool's
// verdict and stay schedulable — so the next attempt is placed on it again,
// fails the same way, and holds it for as long as it keeps retrying. Measured
// on 192.0.2.129: a deployment placed on the one die whose ACL runtime
// cannot create a context (aclrtSetDevice=507033) failed, restarted, and kept
// that die marked healthy.
//
// Nothing is blamed on a workload's own failure: the check is the vendor's
// runtime, so a card that answers stays healthy and only the deployment's own
// error explains it.
//
// A card another instance is serving on is left alone, as a round leaves it.
// The instance that failed shared it (a partition beside others), so the
// reason a round has for not asking holds in full: work is running there,
// which answers whether the card can be used, and a context created beside it
// can disturb it. Asking anyway judged the whole card by one start: on an
// Ascend die with two partitions serving, a third given a 1 GiB quota failed
// to start with 507033, the check that followed answered
// aclrtSetDevice=507033 as well, and the die was withdrawn from scheduling
// while both partitions kept answering requests. CANN's own reason, in the
// failed engine's log, was EE1023 "Alloc Stream resource failed. Reason: Too
// many streams are created": what a die in use had left for one more
// process, which is not what this check exists to find. A card that has really
// failed is still found: its instances stop serving, and the failure of the
// last of them asks it.
func (c *nodeCards) recheckCardsAfterStartFailure(uuid string) {
	smoke := c.smoke.Load()
	if smoke == nil || uuid == "" {
		return
	}
	idents := map[string]bool{}
	given, besides := c.instanceCards(uuid)
	for _, ident := range given {
		if ident != "" {
			idents[ident] = true
		}
	}
	for ident := range servedCards(besides, c.occupancy.identOf) {
		if idents[ident] {
			delete(idents, ident)
			c.deps.log().Info("runtime check after a failed start left a card alone: other instances are serving on it",
				"instance", uuid, "card", ident)
		}
	}
	if len(idents) == 0 {
		return
	}
	if smoke.ctx == nil {
		return
	}
	// Off the reporting path: the check shells out per card, and an instance
	// status must not wait for it.
	go smoke.runner.CheckNow(smoke.ctx, idents)
}

// instanceCards is a seam over the engine, which starts containers and has no
// business in a test of these rules: the cards the instance was given, and
// what the other instances are serving on right now.
func (c *nodeCards) instanceCards(uuid string) ([]string, engine.HeldCards) {
	if c.instanceCardIdents != nil {
		return c.instanceCardIdents(uuid)
	}
	eng := c.deps.engine()
	if eng == nil {
		return nil, engine.HeldCards{}
	}
	return eng.CardIdentsOf(uuid), eng.ServingCardsBesides(uuid)
}

// servedCards names the cards instances are serving on. A card bound by index
// only is named from the cards last probed, like cardsInUse names it; one
// that cannot be named is left out, so its card is asked rather than assumed
// to be serving.
func servedCards(serving engine.HeldCards, identOf func(int) (string, bool)) map[string]bool {
	cards := map[string]bool{}
	for _, ident := range serving.Idents {
		if ident != "" {
			cards[ident] = true
		}
	}
	for _, index := range serving.Indexes {
		if ident, ok := identOf(index); ok {
			cards[ident] = true
		}
	}
	return cards
}
