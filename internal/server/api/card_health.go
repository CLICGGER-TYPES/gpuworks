package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cardhealth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CardHealth is each card's checks as the server holds them in memory, their
// failure records, and the two reads that reach an agent (cardhealth).
type CardHealth interface {
	Node(nodeUUID string) (cardhealth.NodeSnapshot, bool)
	LiveEpisodes(nodeID uint) []cardhealth.Episode
	Detail(ctx context.Context, nodeUUID, ident, check string) (proto.CardCheckDetail, error)
}

// ErrCardHealthUnavailable answers the card health routes of a server built
// without the tracker (Deps.CardHealth nil).
var ErrCardHealthUnavailable = errors.New("card health is not available")

// cardFromQuery is the card a request names by pcie_bdf or uuid, or "" for
// every card of the node.
func cardFromQuery(r *http.Request) string {
	q := r.URL.Query()
	return accelerator.CardIdent(q.Get("uuid"), q.Get("pcie_bdf"))
}

// cardHealthStore reads what the card check use cases need from the store
// into their own types.
type cardHealthStore struct{ st *store.Store }

func (s cardHealthStore) Node(uuid string) (cardhealth.Node, error) {
	node, err := s.st.NodeByUUID(uuid)
	if err != nil {
		return cardhealth.Node{}, err
	}
	return cardhealth.Node{ID: node.ID, UUID: node.UUID}, nil
}

func (s cardHealthStore) NodeWithCards(uuid string) (cardhealth.Node, error) {
	node, err := s.st.NodeWithGPUs(uuid)
	if err != nil {
		return cardhealth.Node{}, err
	}
	out := cardhealth.Node{ID: node.ID, UUID: node.UUID, Cards: make([]cardhealth.NodeCard, len(node.GPUs))}
	for i, g := range node.GPUs {
		out.Cards[i] = cardhealth.NodeCard{Ident: g.Ident, UUID: g.UUID, PCIeBDF: g.PCIeBDF, Name: g.Name, Index: g.Index, Ownership: g.Ownership}
	}
	return out, nil
}

func (s cardHealthStore) Episodes(q cardhealth.EpisodeQuery) ([]cardhealth.Episode, int64, error) {
	rows, total, err := s.st.CardHealthEpisodes(store.CardHealthEpisodeQuery{
		NodeID: q.NodeID, CardIdent: q.CardIdent, CheckID: q.CheckID,
		Offset: q.Offset, Limit: q.Limit, StartedAfter: q.EndedSince,
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]cardhealth.Episode, len(rows))
	for i, r := range rows {
		out[i] = cardhealth.Episode{
			ID: r.ID, NodeID: r.NodeID, CardIdent: r.CardIdent, CheckID: r.CheckID, Status: r.Level, Code: r.Reason,
			StartedAt: r.StartedAt, EndedAt: r.EndedAt, LastSeenAt: r.LastSeenAt, Count: r.Count, Flapping: r.Flapping,
			FirstEvidence: r.FirstEvidence, LatestEvidence: r.LatestEvidence,
		}
	}
	return out, total, nil
}

// writeCardHealthErr answers a card check use case's refusal with the status
// its Kind maps to.
func writeCardHealthErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch cardhealth.KindOf(err) {
	case cardhealth.KindInvalid:
		status = http.StatusBadRequest
	case cardhealth.KindConflict:
		status = http.StatusConflict
	case cardhealth.KindNotFound:
		status = http.StatusNotFound
	case cardhealth.KindBusy:
		w.Header().Set("Retry-After", "1")
		status = http.StatusTooManyRequests
	case cardhealth.KindUpstream:
		status = http.StatusBadGateway
	}
	writeErr(w, status, err)
}

// nodeHealthChecks answers GET /nodes/{uuid}/health-checks: each card's
// checks as the last report gave them, laid out as a table. Read from memory.
func (a *apiHandlers) nodeHealthChecks(w http.ResponseWriter, r *http.Request) {
	if a.d.CardHealth == nil {
		writeErr(w, http.StatusNotFound, ErrCardHealthUnavailable)
		return
	}
	table, err := cardhealth.NodeTable(cardHealthStore{a.d.Store}, a.d.CardHealth.Node,
		cardhealth.Sessions{Online: a.d.Online, Caps: a.d.NodeCaps}, chi.URLParam(r, "uuid"), cardFromQuery(r), time.Now)
	if err != nil {
		writeCardHealthErr(w, err)
		return
	}
	out := dto.CardHealthChecks{
		NodeUUID: table.NodeUUID, Online: table.Online, Reports: table.Reports, Stale: table.Stale,
		Checks: []dto.CardHealthColumn{}, Cards: []dto.CardHealthCard{},
		Summary:     map[string]int{},
		Notice:      toCardHealthNotice(table.Notice),
		MemoryScope: a.memoryScope(),
	}
	if !table.ReceivedAt.IsZero() {
		at := table.ReceivedAt.UTC()
		out.ReceivedAt = &at
	}
	for _, id := range table.Checks {
		spec, _ := accelerator.CardCheckFor(id)
		out.Checks = append(out.Checks, dto.CardHealthColumn{ID: id, PeriodSeconds: int(spec.Period / time.Second)})
	}
	for _, card := range table.Cards {
		dc := dto.CardHealthCard{
			Ident: card.Ident, UUID: card.UUID, PCIeBDF: card.PCIeBDF, Name: card.Name, Index: card.Index,
			Worst: cardhealth.Worst(card.Cells), CanRecheck: table.CanRecheck, Cells: make([]dto.CardHealthCell, 0, len(card.Cells)),
		}
		for _, cell := range card.Cells {
			dcell := dto.CardHealthCell{Check: cell.Check, Status: cell.Status, Code: cell.Code, DurationMS: cell.DurationMS, Stale: cell.Stale}
			if !cell.CheckedAt.IsZero() {
				at := cell.CheckedAt
				dcell.CheckedAt = &at
			}
			dc.Cells = append(dc.Cells, dcell)
			out.Summary[cell.Status]++
		}
		out.Cards = append(out.Cards, dc)
	}
	writeJSON(w, http.StatusOK, out)
}

func toCardHealthNotice(n *cardhealth.Notice) *dto.CardHealthNotice {
	if n == nil {
		return nil
	}
	level := dto.CardHealthNoticeInfo
	if n.Warning {
		level = dto.CardHealthNoticeWarning
	}
	return &dto.CardHealthNotice{Code: n.Code, Level: level}
}

// nodeHealthRecords answers GET /nodes/{uuid}/health-records: the stretches
// in which a check warned or failed, open ones first, then the newest; one
// card's with pcie_bdf or uuid, one check's with check.
func (a *apiHandlers) nodeHealthRecords(w http.ResponseWriter, r *http.Request) {
	if a.d.CardHealth == nil {
		writeErr(w, http.StatusNotFound, ErrCardHealthUnavailable)
		return
	}
	st := cardHealthStore{a.d.Store}
	node, err := cardhealth.FindNode(st, chi.URLParam(r, "uuid"))
	if err != nil {
		writeCardHealthErr(w, err)
		return
	}
	q, err := parseListQuery(r, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	episodes, total, err := cardhealth.Records(st, a.d.CardHealth.LiveEpisodes, node.ID, cardhealth.RecordFilter{
		Card: cardFromQuery(r), Check: r.URL.Query().Get("check"), Offset: q.offset(), Limit: q.pageSize,
	}, time.Now)
	if err != nil {
		writeCardHealthErr(w, err)
		return
	}
	cards := map[string]cardhealth.NodeCard{}
	for _, card := range node.Cards {
		cards[card.Ident] = card
	}
	now := time.Now().UTC()
	out := dto.CardHealthRecords{Records: make([]dto.CardHealthRecord, 0, len(episodes)), Total: total, Page: q.page, PageSize: q.pageSize,
		RetentionDays: int(cardhealth.Retention / (24 * time.Hour))}
	for _, ep := range episodes {
		out.Records = append(out.Records, toCardHealthRecord(ep, cards, now))
	}
	writeJSON(w, http.StatusOK, out)
}

func toCardHealthRecord(ep cardhealth.Episode, cards map[string]cardhealth.NodeCard, now time.Time) dto.CardHealthRecord {
	rec := dto.CardHealthRecord{
		ID: ep.ID, CardIdent: ep.CardIdent, Check: ep.CheckID, Status: ep.Status, Code: ep.Code,
		StartedAt: ep.StartedAt.UTC(), LastSeenAt: ep.LastSeenAt.UTC(), Count: ep.Count, Flapping: ep.Flapping,
		Ongoing:        ep.EndedAt == nil,
		FirstEvidence:  healthFields(ep.FirstEvidence),
		LatestEvidence: healthFields(ep.LatestEvidence),
	}
	end := now
	if ep.EndedAt != nil {
		e := ep.EndedAt.UTC()
		rec.EndedAt, end = &e, e
	}
	rec.DurationSeconds = int64(end.Sub(ep.StartedAt) / time.Second)
	if card, ok := cards[ep.CardIdent]; ok {
		index := card.Index
		rec.CardIndex, rec.CardName, rec.PCIeBDF = &index, card.Name, card.PCIeBDF
	} else {
		rec.Removed = true
	}
	return rec
}

func healthFields(text string) []dto.GPUHealthField {
	fields := accelerator.ParseHealthEvidence(text)
	out := make([]dto.GPUHealthField, 0, len(fields))
	for _, f := range fields {
		out = append(out, dto.GPUHealthField{Name: f.Name, Value: f.Value})
	}
	return out
}

// nodeHealthCheckDetail answers GET /nodes/{uuid}/health-checks/detail: the
// last run of one check on one card, asked of the agent, which answers from
// memory and runs nothing (cardhealth.LastRun).
func (a *apiHandlers) nodeHealthCheckDetail(w http.ResponseWriter, r *http.Request) {
	if a.d.CardHealth == nil {
		writeErr(w, http.StatusNotFound, ErrCardHealthUnavailable)
		return
	}
	detail, err := cardhealth.LastRun(r.Context(), cardHealthStore{a.d.Store}, a.cardCheckSessions(), a.d.CardHealth.Detail,
		chi.URLParam(r, "uuid"), cardFromQuery(r), r.URL.Query().Get("check"))
	if err != nil {
		writeCardHealthErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toCardCheckDetail(detail))
}

// recheckCard answers POST /nodes/{uuid}/gpus/recheck: the runtime check on
// one card, now (cardhealth.Recheck).
func (a *apiHandlers) recheckCard(w http.ResponseWriter, r *http.Request) {
	var req dto.CardRecheckRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	detail, err := cardhealth.Recheck(r.Context(), cardHealthStore{a.d.Store}, a.cardCheckSessions(), a.d.CallNode,
		chi.URLParam(r, "uuid"), accelerator.CardIdent(req.UUID, req.PCIeBDF))
	if err != nil {
		writeCardHealthErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toCardCheckDetail(detail))
}

// cardCheckSessions is the agent sessions as a request that is sent to an
// agent sees them. The table, which only shows whether a node is online,
// takes less: asking whether a session is reconnecting counts as reaching
// the agent (ADR 0126 decision 3).
func (a *apiHandlers) cardCheckSessions() cardhealth.Sessions {
	return cardhealth.Sessions{Online: a.d.Online, Reconnecting: a.nodeSessionReconnecting, Caps: a.d.NodeCaps}
}

func toCardCheckDetail(d proto.CardCheckDetail) dto.CardCheckDetail {
	out := dto.CardCheckDetail{Ident: d.Ident, Check: d.Check, Last: toCardCheckRun(d.Last), LastRan: toCardCheckRun(d.LastRan), LastProblem: toCardCheckRun(d.LastProblem)}
	if at, err := time.Parse(time.RFC3339, d.AgentStartedAt); err == nil {
		out.AgentStartedAt = &at
	}
	return out
}

func toCardCheckRun(r *proto.CardCheckRun) *dto.CardCheckRun {
	if r == nil {
		return nil
	}
	out := &dto.CardCheckRun{Status: r.Status, Code: r.Code, DurationMS: r.DurationMS, Probe: r.Probe, Evidence: []dto.GPUHealthField{}}
	if at, err := time.Parse(time.RFC3339, r.At); err == nil {
		out.At = at.UTC()
	}
	for _, f := range r.Evidence {
		out.Evidence = append(out.Evidence, dto.GPUHealthField{Name: f.Name, Value: f.Value})
	}
	return out
}
