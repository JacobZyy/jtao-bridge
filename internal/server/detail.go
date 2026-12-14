package server

import (
	"net/http"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type BugDetailResponse struct {
	OK          bool                   `json:"ok"`
	Card        store.BugCardWithLinks `json:"card"`
	Detail      *meegle.WorkItemDetail `json:"detail,omitempty"`
	DetailError string                 `json:"detailError,omitempty"`
}

type BugResolveFieldsResponse struct {
	OK              bool                      `json:"ok"`
	BugID           string                    `json:"bugId"`
	TargetStateKey  string                    `json:"targetStateKey"`
	TargetStateName string                    `json:"targetStateName"`
	Fields          []meegle.ResolveFieldSpec `json:"fields"`
}

func (b *Bridge) queryBugCard(w http.ResponseWriter, r *http.Request) (store.BugCard, bool) {
	id := strings.TrimSpace(r.URL.Query().Get("bugId"))
	if !requireBugID(w, id) {
		return store.BugCard{}, false
	}
	card, err := b.db.GetBugCard(r.Context(), id)
	if err != nil {
		writeResult(w, nil, err)
		return store.BugCard{}, false
	}
	return card, true
}

func (b *Bridge) bugDetail(w http.ResponseWriter, r *http.Request) {
	card, ok := b.queryBugCard(w, r)
	if !ok {
		return
	}
	linked, err := b.CardWithLinks(r.Context(), card)
	if err != nil {
		writeResult(w, nil, err)
		return
	}
	result := BugDetailResponse{OK: true, Card: linked}
	if card.MeegleProjectKey != "" && card.MeegleWorkItemID != "" {
		detail, err := b.meegle.GetWorkItemDetail(r.Context(), card.MeegleProjectKey, card.MeegleWorkItemID)
		if err != nil {
			result.DetailError = err.Error()
		} else {
			result.Detail = &detail
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (b *Bridge) resolveFields(w http.ResponseWriter, r *http.Request) {
	card, ok := b.queryBugCard(w, r)
	if !ok {
		return
	}
	result := BugResolveFieldsResponse{
		OK: true, BugID: card.ID, TargetStateKey: bug.ResolvedStateKey, TargetStateName: bug.ResolvedStateName,
		Fields: []meegle.ResolveFieldSpec{},
	}
	if card.MeegleProjectKey != "" && card.MeegleWorkItemID != "" {
		fields, err := b.meegle.ListUnfinishedResolveFields(r.Context(), card.MeegleProjectKey, card.MeegleWorkItemID, result.TargetStateKey)
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		result.Fields = fields
	}
	writeJSON(w, http.StatusOK, result)
}
