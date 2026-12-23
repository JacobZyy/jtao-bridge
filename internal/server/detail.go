package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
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
	Cached      bool                   `json:"cached"`
	FetchedAt   string                 `json:"fetchedAt"`
	OK          bool                   `json:"ok"`
	Card        store.BugCardWithLinks `json:"card"`
	Detail      *meegle.WorkItemDetail `json:"detail,omitempty"`
	DetailError string                 `json:"detailError,omitempty"`
}

type BugResolveFieldsResponse struct {
	OK              bool                      `json:"ok"`
	Cached          bool                      `json:"cached,omitempty"`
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
	ctx := r.Context()
	result := BugDetailResponse{OK: true}
	if card.MeegleProjectKey != "" && card.MeegleWorkItemID != "" {
		if r.URL.Query().Get("refresh") != "1" {
			detail, at, err := b.cachedDetail(ctx, card)
			if err != nil {
				writeResult(w, nil, err)
				return
			}
			result.Detail, result.FetchedAt, result.Cached = detail, at, detail != nil
		}
		if !result.Cached {
			detail, err := b.meegle.GetWorkItemDetail(ctx, card.MeegleProjectKey, card.MeegleWorkItemID)
			if err != nil {
				result.DetailError = err.Error()
			} else {
				at := time.Now().UTC()
				if err := b.saveDetail(ctx, card, detail, at); err != nil {
					writeResult(w, nil, err)
					return
				}
				result.Detail = &detail
				result.FetchedAt = at.Format(time.RFC3339Nano)
				card, err = b.db.GetBugCard(ctx, card.ID)
				if err != nil {
					writeResult(w, nil, err)
					return
				}
			}
		}
	}
	linked, err := b.CardWithLinks(ctx, card)
	if err != nil {
		writeResult(w, nil, err)
		return
	}
	result.Card = linked
	writeJSON(w, http.StatusOK, result)
}

func (b *Bridge) cachedDetail(ctx context.Context, card store.BugCard) (*meegle.WorkItemDetail, string, error) {
	data, at, err := b.db.GetBugDetailCache(ctx, card.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var detail meegle.WorkItemDetail
	if json.Unmarshal(data, &detail) != nil || detail.ProjectKey != card.MeegleProjectKey || detail.WorkItemID != card.MeegleWorkItemID {
		return nil, "", nil
	}
	return &detail, at, nil
}

func (b *Bridge) saveDetail(ctx context.Context, card store.BugCard, detail meegle.WorkItemDetail, at time.Time) error {
	data, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	patch := store.BugDetailPatch{Description: detail.Description}
	if reporter := cmp.Or(detail.Reporter.Name, detail.Reporter.UserKey); reporter != "" {
		patch.Reporter = &reporter
	}
	if detail.HasLinkedStory {
		patch.StoryID, patch.StoryName = &detail.LinkedStoryID, &detail.LinkedStoryName
	}
	changed, err := b.db.UpsertBugDetailCache(ctx, card, patch, data, at)
	if err == nil && changed {
		b.notify()
	}
	return err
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
	if errors.Is(err, errUnsupportedResource) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": errUnsupportedResource.Error(), "code": "unsupported_resource_type"})
		return
	}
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
	if cached, _, _ := b.cachedDetail(ctx, card); cached != nil {
		if src := imageURLAt(cached.ImageURLs, index); src != "" {
			return src
		}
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
	if card.MeegleProjectKey == "" || card.MeegleWorkItemID == "" {
		writeJSON(w, http.StatusOK, result)
		return
	}
	ctx := r.Context()
	refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	var pair meegle.ResolveTextFields
	if refresh {
		b.meegle.InvalidateIssueMetadata(card.MeegleProjectKey)
	} else {
		data, err := b.db.GetResolveFieldsCache(ctx, card.MeegleProjectKey, result.TargetStateKey)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeResult(w, nil, err)
			return
		}
		pair, result.Cached = decodeResolveFieldsCache(data)
	}
	fields, err := b.meegle.ListUnfinishedResolveFields(ctx, card.MeegleProjectKey, card.MeegleWorkItemID, result.TargetStateKey)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	if !result.Cached {
		pair, err = b.meegle.ProjectResolveTextFields(ctx, card.MeegleProjectKey)
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		data, err := marshalResolveFieldSchema(pair.WithUnfinished(nil))
		if err == nil {
			err = b.db.UpsertResolveFieldsCache(ctx, card.MeegleProjectKey, result.TargetStateKey, data)
		}
		if err != nil {
			writeResult(w, nil, err)
			return
		}
		b.notify()
	}
	result.Fields = pair.WithUnfinished(fields)
	writeJSON(w, http.StatusOK, result)
}

// Only persist project metadata. The live response keeps the work item's current values.
func marshalResolveFieldSchema(fields []meegle.ResolveFieldSpec) ([]byte, error) {
	type schemaField struct {
		FieldKey  string               `json:"fieldKey"`
		FieldName string               `json:"fieldName"`
		FieldType string               `json:"fieldType"`
		Required  bool                 `json:"required"`
		Options   []meegle.FieldOption `json:"options"`
	}
	schema := make([]schemaField, len(fields))
	for i, field := range fields {
		schema[i] = schemaField{
			FieldKey: field.FieldKey, FieldName: field.FieldName, FieldType: field.FieldType,
			Required: field.Required, Options: field.Options,
		}
	}
	return json.Marshal(schema)
}

func decodeResolveFieldsCache(data []byte) (meegle.ResolveTextFields, bool) {
	var fields []meegle.ResolveFieldSpec
	if json.Unmarshal(data, &fields) != nil || len(fields) != 2 {
		return meegle.ResolveTextFields{}, false
	}
	for i := range fields {
		fields[i].CurrentValue = ""
	}
	pair, err := meegle.IdentifyResolveTextFields(fields)
	return pair, err == nil
}
