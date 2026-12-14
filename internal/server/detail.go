package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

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

func (b *Bridge) bugImage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Has("url") {
		writeError(w, http.StatusBadRequest, errors.New("url is not accepted"))
		return
	}
	index, err := strconv.Atoi(query.Get("index"))
	if err != nil || index < 0 || len(query["index"]) != 1 {
		writeError(w, http.StatusBadRequest, errors.New("index must be a non-negative integer"))
		return
	}
	card, ok := b.queryBugCard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	src := b.bugImageURL(ctx, card, index)
	if src == "" {
		writeError(w, http.StatusNotFound, errors.New("bug image not found"))
		return
	}
	image, err := b.openBugImage(ctx, card, index, src)
	if errors.Is(err, errUnsupportedImage) {
		writeError(w, http.StatusUnsupportedMediaType, err)
		return
	}
	if err != nil {
		// CLI diagnostics can contain the signed attachment URL.
		writeError(w, http.StatusBadGateway, errors.New("could not load bug image"))
		return
	}
	defer image.Close()
	w.Header().Set("Content-Type", image.mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("Content-Length", strconv.FormatInt(image.size, 10))
	_, _ = io.CopyN(w, image.File, image.size)
}

func (b *Bridge) bugImageURL(ctx context.Context, card store.BugCard, index int) string {
	if card.MeegleProjectKey == "" || card.MeegleWorkItemID == "" {
		return ""
	}
	_, images := meegle.SplitDescription(card.Description)
	if src := imageURLAt(images, index); src != "" {
		return src
	}
	// A newly attached screenshot may already be visible in the live detail dialog.
	detail, err := b.meegle.GetWorkItemDetail(ctx, card.MeegleProjectKey, card.MeegleWorkItemID)
	if err != nil {
		return ""
	}
	return imageURLAt(detail.ImageURLs, index)
}

// SplitDescription deduplicates in source order. Count only usable HTTP(S)
// links, as the dialog does, without rewriting the signed URL.
func imageURLAt(images []string, index int) string {
	for _, raw := range images {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
			continue
		}
		if index == 0 {
			return raw
		}
		index--
	}
	return ""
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
