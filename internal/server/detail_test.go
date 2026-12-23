package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

// Compare wire keys independently of the response structs' JSON tags.
func assertWireJSON(t *testing.T, body []byte, expected string) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s, want %s", body, expected)
	}
}

func TestBugReadEndpointsRequireLocalIDAndSkipUnlinkedCards(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "local", MeegleProjectKey: "frontend", Description: "Stored description"})
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		t.Fatalf("unexpected upstream call %v", args)
		return nil, nil, nil
	}))
	for _, path := range []string{"/api/bugs/detail", "/api/bugs/resolve-fields"} {
		request(t, b, "GET", path, "", http.StatusBadRequest)
		request(t, b, "GET", path+"?bugId=%20", "", http.StatusBadRequest)
		request(t, b, "GET", path+"?bugId=missing", "", http.StatusNotFound)
		post(t, b, path+"?bugId=local", "{}", http.StatusMethodNotAllowed)
	}
	fields := request(t, b, "GET", "/api/bugs/resolve-fields?bugId=local", "", http.StatusOK)
	assertWireJSON(t, fields.Body.Bytes(), `{
		"ok":true,"bugId":"local","targetStateKey":"RESOLVED","targetStateName":"已解决","fields":[]
	}`)
	result := responseAs[BugDetailResponse](t, request(t, b, "GET", "/api/bugs/detail?bugId=local", "", http.StatusOK))
	if !result.OK || result.Card.ID != "local" || result.Card.Description != "Stored description" ||
		result.Card.LinkedWorkItems == nil || result.Detail != nil || result.DetailError != "" {
		t.Fatalf("local detail = %+v", result)
	}
}

func resolveMetadata(op string, category bool) []byte {
	switch op {
	case "list-state-required":
		if category {
			return []byte(`{"data":{"form_items":[{"key":"category","current_value":"layout"}]}}`)
		}
		return []byte(`{"data":{"form_items":[]}}`)
	case "meta-fields":
		return []byte(`{"data":{"list":[{"field_key":"fix_key","field_name":"Solution","field_type":"multi-text"},{"field_key":"cause_key","field_name":"Root Cause","field_type":"multi-text"},{"field_key":"category","field_name":"Category","field_type":"tree-select","option":[{"option_id":"leaf-1","option_name":"Layout"}]}]}}`)
	}
	return nil
}

func TestResolveFieldsRefreshReloadsProjectMetadata(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42"})
	causeKey := "cause_key"
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		data := resolveMetadata(args[1], false)
		return bytes.ReplaceAll(data, []byte("cause_key"), []byte(causeKey)), nil, nil
	}))
	checkCause := func(want string) {
		t.Helper()
		pair, err := b.meegle.ProjectResolveTextFields(t.Context(), "frontend")
		if err != nil || pair.RootCause.FieldKey != want {
			t.Fatalf("root cause = %q, want %q, err = %v", pair.RootCause.FieldKey, want, err)
		}
	}
	checkCause("cause_key")
	causeKey = "new_cause"
	checkCause("cause_key")
	got := responseAs[BugResolveFieldsResponse](t, request(t, b, "GET", "/api/bugs/resolve-fields?bugId=bug&refresh=1", "", http.StatusOK))
	if len(got.Fields) != 2 || got.Fields[0].FieldKey != "new_cause" {
		t.Fatalf("refreshed fields = %+v", got.Fields)
	}
	causeKey = "later_cause"
	checkCause("new_cause")
}

func TestResolveFieldsProjectCacheAndLiveRequirements(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", ColumnStatus: store.ColumnResolved, ExternalSyncStatus: store.SyncFailed})
	addCard(t, b, store.BugCard{ID: "other", MeegleProjectKey: "frontend", MeegleWorkItemID: "43"})
	for project, data := range map[string]string{"frontend": `[{"fieldKey":"old"}]`, "empty": "[]", "broken": "invalid"} {
		if err := b.db.UpsertResolveFieldsCache(t.Context(), project, "RESOLVED", []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	fail := false
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if fail {
			return nil, nil, errors.New("offline")
		}
		data := resolveMetadata(args[1], slices.Contains(args, "42"))
		if data == nil {
			t.Fatalf("unexpected command %v", args)
		}
		return data, nil, nil
	}))
	const path = "/api/bugs/resolve-fields?bugId="
	get := func(id string) BugResolveFieldsResponse {
		return responseAs[BugResolveFieldsResponse](t, request(t, b, "GET", path+id, "", 200))
	}
	got := get("bug")
	if got.Cached || len(got.Fields) != 3 || got.Fields[2].CurrentValue != "layout" || got.Fields[2].Options[0].ID != "leaf-1" {
		t.Fatalf("initial %+v", got)
	}
	if got = get("other"); !got.Cached || len(got.Fields) != 2 || got.Fields[0].FieldKey != "cause_key" || got.Fields[1].FieldKey != "fix_key" {
		t.Fatalf("other %+v", got)
	}
	if got = get("bug&refresh=1"); got.Cached || len(got.Fields) != 3 {
		t.Fatalf("refresh %+v", got)
	}
	fail = true
	request(t, b, "GET", path+"bug&refresh=true", "", 502)
	data, err := b.db.GetResolveFieldsCache(t.Context(), "frontend", "RESOLVED")
	if err != nil || strings.Contains(string(data), "category") || strings.Contains(string(data), "currentValue") {
		t.Fatalf("cache %s %v", data, err)
	}
	snapshot := responseAs[BugOverviewSnapshot](t, request(t, b, "GET", "/api/bugs/overview", "", 200))
	if len(snapshot.ResolveFieldsByProject) != 1 || len(snapshot.ResolveFieldsByProject["frontend"]) != 2 {
		t.Fatalf("overview %+v", snapshot.ResolveFieldsByProject)
	}
}

func TestBugDetailIncludesLinksAndNormalizedWorkItem(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "Local copy"})
	link := store.BugWorkItemLink{BugID: "bug", WorkspacePath: "/fixture", WorkItemID: "fix", State: "done"}
	if err := b.db.CreateBugWorkItemLink(t.Context(), link); err != nil {
		t.Fatal(err)
	}
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args[:2], " ") {
		case "workitem get":
			return []byte(`{"data":{
				"work_item_attribute":{"work_item_status":{"key":"OPEN","name":"Open"}},
				"role_members":{"reporter":{"key":"qa","name":"Tester"}},
				"work_item_fields":[{"key":"description","value":"Live copy"},{"key":"notes","value":"Check size"}]}}`), nil, nil
		case "workitem meta-fields":
			return []byte(`{"data":{"list":[{"field_key":"notes","field_name":"Notes","field_type":"text"}]}}`), nil, nil
		case "comment list":
			return []byte(`{"data":{"list":[{"id":7,"author_name":"Tester","created_at":123,"content":"Confirmed"}]}}`), nil, nil
		default:
			t.Fatalf("unexpected command %v", args)
			return nil, nil, nil
		}
	}))
	w := request(t, b, "GET", "/api/bugs/detail?bugId=bug", "", http.StatusOK)
	result := responseAs[BugDetailResponse](t, w)
	if !result.OK || result.Card.ID != "bug" || result.Card.Description != "Live copy" || result.DetailError != "" ||
		len(result.Card.LinkedWorkItems) != 1 || result.Card.LinkedWorkItems[0].WorkItemID != link.WorkItemID {
		t.Fatalf("detail = %s", w.Body)
	}
	raw := responseAs[map[string]json.RawMessage](t, w)
	assertWireJSON(t, raw["detail"], `{
		"workItemId":"42","projectKey":"frontend","statusKey":"OPEN","statusName":"Open",
		"reporter":{"userKey":"qa","name":"Tester","email":"","avatarUrl":""},"operators":[],"currentOperators":[],
		"linkedStoryId":"","linkedStoryName":"","cleanDescription":"Live copy","imageUrls":[],
		"displayFields":[{"fieldKey":"notes","fieldName":"Notes","fieldType":"text","valueText":"Check size"}],
		"comments":[{"id":"7","authorName":"Tester","createdAt":"123","content":"Confirmed"}]
	}`)
}

func TestBugReadsWhenUpstreamIsOffline(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "Cached"})
	b.meegle = meegle.New("", testRunner(func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, nil, errors.New("offline")
	}))
	w := request(t, b, "GET", "/api/bugs/detail?bugId=bug", "", http.StatusOK)
	raw := responseAs[map[string]json.RawMessage](t, w)
	card := responseAs[BugDetailResponse](t, w).Card
	if string(raw["ok"]) != "true" || raw["detail"] != nil || !strings.Contains(string(raw["detailError"]), "offline") ||
		card.ID != "bug" || card.Description != "Cached" || card.LinkedWorkItems == nil {
		t.Fatalf("degraded detail = %s", w.Body)
	}
	w = request(t, b, "GET", "/api/bugs/resolve-fields?bugId=bug", "", http.StatusBadGateway)
	if !strings.Contains(responseAs[map[string]string](t, w)["error"], "offline") {
		t.Fatalf("field discovery error = %s", w.Body)
	}
}

func stubImageDownload(t *testing.T, b *Bridge, download func(src, dest string) error) {
	t.Helper()
	b.meegle = meegle.New("", testRunner(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		if binary != "meegle" || len(args) != 10 || !slices.Equal(args, []string{
			"attachment", "+download", args[2], "--project-key", "frontend", "--work-item-id", "42",
			"--output", args[8], "--overwrite",
		}) {
			t.Fatalf("unexpected command %q %q", binary, args)
		}
		return nil, nil, download(args[2], args[8])
	}))
}

func TestBugImageServesAndCachesBySource(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{
		ID: "../bug-1", MeegleProjectKey: "frontend", MeegleWorkItemID: "42",
		Description: `![a](http://img.test/a) <!-- ![](https://img.test/hidden) --> <img src="http://img.test/a">
			![](file:///local) <img src="https://img.test/b?x=1&amp;y=2">`,
	})
	var screenshot bytes.Buffer
	if err := png.Encode(&screenshot, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	var calls []string
	stubImageDownload(t, b, func(src, dest string) error {
		calls = append(calls, src)
		return os.WriteFile(dest, screenshot.Bytes(), 0o600)
	})
	const route = "/api/bugs/image?bugId=..%2Fbug-1&index=1"
	for range 2 {
		w := request(t, b, "GET", route, "", http.StatusOK)
		if w.Header().Get("Content-Type") != "image/png" || w.Header().Get("X-Content-Type-Options") != "nosniff" ||
			w.Header().Get("Cache-Control") != "private, max-age=300" || !bytes.Equal(w.Body.Bytes(), screenshot.Bytes()) {
			t.Fatalf("unexpected screenshot response: %v, %d bytes", w.Header(), w.Body.Len())
		}
	}
	const original = "https://img.test/b?x=1&y=2"
	if !slices.Equal(calls, []string{original}) {
		t.Fatalf("downloads = %q", calls)
	}
	path := filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_DB")), "bug-images", "___bug-1", "img-1")
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, screenshot.Bytes()) {
		t.Fatalf("cached image = %d bytes, %v", len(data), err)
	}
	// Even a different raster image must not be reused with the old digest.
	if err := os.WriteFile(path, []byte("GIF89a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := request(t, b, "GET", route, "", http.StatusOK); !bytes.Equal(w.Body.Bytes(), screenshot.Bytes()) {
		t.Fatal("served changed cache bytes")
	}

	card, err := b.db.GetBugCard(t.Context(), "../bug-1")
	if err != nil {
		t.Fatal(err)
	}
	card.Description = "![](http://img.test/a) ![](https://img.test/replacement)"
	if err := b.db.UpdateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	request(t, b, "GET", route, "", http.StatusOK)
	if !slices.Equal(calls, []string{original, original, "https://img.test/replacement"}) {
		t.Fatalf("downloads after editing description = %q", calls)
	}
}

func TestBugImageRejectsCacheSymlinks(t *testing.T) {
	for _, name := range []string{"bug-images", "bug-images/bug", "bug-images/bug/img-0"} {
		t.Run(name, func(t *testing.T) {
			b := bridgeFixture(t)
			addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "![](https://img.test/a)"})
			stubImageDownload(t, b, func(_, _ string) error {
				t.Fatal("attempted download through a symlink")
				return nil
			})
			link := filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_DB")), name)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			request(t, b, "GET", "/api/bugs/image?bugId=bug&index=0", "", http.StatusBadGateway)
		})
	}
}

func TestBugImageReplacementPreservesOpenStream(t *testing.T) {
	b := bridgeFixture(t)
	card := store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42"}
	const first = "https://img.test/first"
	stubImageDownload(t, b, func(src, dest string) error {
		if src == first {
			if err := os.WriteFile(dest, []byte("GIF89a"), 0o600); err != nil {
				return err
			}
			return os.Truncate(dest, 10<<20)
		}
		return os.WriteFile(dest, []byte("GIF87a"), 0o600)
	})
	stream, err := b.openBugImage(t.Context(), card, 0, first)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	replacement, err := b.openBugImage(t.Context(), card, 0, "https://img.test/second")
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	header := make([]byte, 6)
	if _, err := stream.Read(header); err != nil || string(header) != "GIF89a" || stream.size != 10<<20 {
		t.Fatalf("original stream = %q, size = %d, %v", header, stream.size, err)
	}
}

func TestBugImageRejectsInvalidRequests(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "![](https://img.test/one)"})
	addCard(t, b, store.BugCard{ID: "local", Description: "![](https://img.test/local)"})
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		t.Fatalf("unexpected upstream call %q", args)
		return nil, nil, nil
	}))
	const route = "/api/bugs/image?"
	for _, query := range []string{
		"index=0", "bugId=bug", "bugId=bug&index=", "bugId=bug&index=-1", "bugId=bug&index=1.5",
		"bugId=bug&index=abc", "bugId=bug&index=0&index=1", "bugId=bug&index=0&url=https://other.test/a",
	} {
		request(t, b, "GET", route+query, "", http.StatusBadRequest)
	}
	request(t, b, "GET", route+"bugId=missing&index=0", "", http.StatusNotFound)
	request(t, b, "GET", route+"bugId=local&index=0", "", http.StatusNotFound)
	post(t, b, route+"bugId=bug&index=0", "{}", http.StatusMethodNotAllowed)
}

func TestBugImageUsesLiveDetailForMissingIndex(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "![](https://img.test/1)"})
	downloads := 0
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args[:2], " ") {
		case "workitem get":
			return []byte(`{"data":{"work_item_attribute":{"work_item_status":{"key":"OPEN"},
				"description":"![](https://img.test/1) ![](https://img.test/2) ![](https://img.test/2) ![](https://img.test/3) ![](https://img.test/4) ![](https://img.test/5)"}}}`), nil, nil
		case "workitem meta-fields", "comment list":
			return []byte(`{"data":{"list":[]}}`), nil, nil
		case "attachment +download":
			downloads++
			if args[2] != "https://img.test/5" {
				t.Fatalf("unexpected live source %q", args[2])
			}
			return nil, nil, os.WriteFile(args[8], []byte("GIF89a"), 0o600)
		default:
			t.Fatalf("unexpected command %q", args)
			return nil, nil, nil
		}
	}))
	const route = "/api/bugs/image?bugId=bug&index="
	w := request(t, b, "GET", route+"4", "", http.StatusOK)
	request(t, b, "GET", route+"5", "", http.StatusNotFound)
	if downloads != 1 || w.Body.String() != "GIF89a" || w.Header().Get("Content-Type") != "image/gif" {
		t.Fatalf("live image = %q, headers = %v, downloads = %d", w.Body, w.Header(), downloads)
	}
}

func TestBugImageRejectsBadDownloads(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		status        int
	}{
		{"svg", `<svg xmlns="http://www.w3.org/2000/svg"></svg>`, http.StatusUnsupportedMediaType},
		{"html", "<!DOCTYPE html><html>login</html>", http.StatusUnsupportedMediaType},
		{"text", "not an image", http.StatusUnsupportedMediaType},
		{"empty", "", http.StatusBadGateway},
		{"oversized", "GIF89a", http.StatusBadGateway},
		{"failed", "GIF89a", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bridgeFixture(t)
			addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "![](https://img.test/fake.png?secret)"})
			stubImageDownload(t, b, func(_, dest string) error {
				if err := os.WriteFile(dest, []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
				switch tc.name {
				case "oversized":
					return os.Truncate(dest, (10<<20)+1)
				case "failed":
					return errors.New("secret download error")
				}
				return nil
			})
			w := request(t, b, "GET", "/api/bugs/image?bugId=bug&index=0", "", tc.status)
			if strings.Contains(w.Body.String(), "secret") || w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("unsafe error response: %v %s", w.Header(), w.Body)
			}
			dir := filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_DB")), "bug-images", "bug")
			if entries, err := os.ReadDir(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rejected download left cache entries %v, %v", entries, err)
			}
		})
	}
}

func TestBugImageMIME(t *testing.T) {
	for header, want := range map[string]string{
		"\x89PNG\r\n\x1a\n":            "image/png",
		"\xff\xd8\xff":                 "image/jpeg",
		"GIF87a":                       "image/gif",
		"RIFF\x10\x00\x00\x00WEBPVP8L": "image/webp",
		"\x00\x00\x00\x10ftypavif\x00\x00\x00\x00":     "image/avif",
		"\x00\x00\x00\x14ftypmif1\x00\x00\x00\x00avif": "image/avif",
		"\x00\x00\x00\x10ftypmif1avif":                 "",
		"\x00\x00\x00\x10ftypmif1\x00\x00\x00\x00avif": "",
		"BM":                    "image/bmp",
		"\x00\x00\x01\x00":      "",
		"<!--ftypavif--><svg/>": "",
		"\x00\x00\x00\x10ftypmp42\x00\x00\x00\x00": "",
	} {
		if got := bugImageMIME([]byte(header)); got != want {
			t.Errorf("MIME for %q = %q, want %q", header, got, want)
		}
	}
}

func TestBugDetailCacheRefreshAndNotify(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", ColumnStatus: store.ColumnFixing, TriageSummary: "keep"})
	var calls atomic.Int32
	description := "first"
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		calls.Add(1)
		if args[1] != "get" {
			return []byte(`{"data":{"list":[]}}`), nil, nil
		}
		return []byte(`{"data":{"work_item_attribute":{"work_item_status":{"key":"OPEN"},"description":"` + description + `"},"role_members":{"reporter":{"name":"Tester","key":"qa"}},"work_item_fields":[{"key":"_field_linked_story","value":{"id":123,"name":"Cart"}}]}}`), nil, nil
	}))
	read := func(query string, notify bool) BugDetailResponse {
		before := b.changes()
		result := responseAs[BugDetailResponse](t, request(t, b, "GET", "/api/bugs/detail?bugId=bug"+query, "", http.StatusOK))
		if _, err := time.Parse(time.RFC3339, result.FetchedAt); err != nil {
			t.Fatalf("detail %+v: %v", result, err)
		}
		select {
		case <-before:
			if !notify {
				t.Fatal("unexpected notification")
			}
		default:
			if notify {
				t.Fatal("missing notification")
			}
		}
		return result
	}
	first := read("", true)
	description = "second"
	hit := read("", false)
	if first.Cached || !hit.Cached || first.FetchedAt != hit.FetchedAt || hit.Detail.CleanDescription != "first" || calls.Load() != 3 {
		t.Fatalf("cache hit %+v calls %d", hit, calls.Load())
	}
	fresh := read("&refresh=1", true)
	card := fresh.Card
	if fresh.Cached || card.Description != "second" || card.Reporter != "Tester" || card.MeegleStoryID != "123" || card.MeegleStoryName != "Cart" || card.ColumnStatus != store.ColumnFixing || card.TriageSummary != "keep" {
		t.Fatalf("refresh %+v", fresh)
	}
	read("&refresh=1", false)
	if hit := read("", false); !hit.Cached || hit.Detail.CleanDescription != "second" {
		t.Fatalf("stale %+v", hit)
	}
}

func TestUnsupportedImageUsesDetailCache(t *testing.T) {
	b := bridgeFixture(t)
	card := store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "![](https://img.test/old) ![](https://img.test/fallback)"}
	addCard(t, b, card)
	const src = "https://img.test/new?token=secret"
	if err := b.saveDetail(t.Context(), card, meegle.WorkItemDetail{ProjectKey: "frontend", WorkItemID: "42", ImageURLs: []string{src}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := b.bugImageURL(t.Context(), card, 1); got != "https://img.test/fallback" {
		t.Fatal(got)
	}
	calls := 0
	stubImageDownload(t, b, func(url, _ string) error {
		calls++
		if url != src {
			t.Fatal("did not use cached detail")
		}
		return errors.New("resource type 25 is not configured " + url)
	})
	for range 2 {
		w := request(t, b, "GET", "/api/bugs/image?bugId=bug&index=0", "", http.StatusUnprocessableEntity)
		assertWireJSON(t, w.Body.Bytes(), `{"error":"Meegle CLI does not support downloading this attachment type","code":"unsupported_resource_type"}`)
	}
	if calls != 1 {
		t.Fatalf("downloads %d", calls)
	}
	dir := filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_DB")), "bug-images", "bug")
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected image directory %v", err)
	}
}

func TestOverlappingDetailRefreshPreservesOmittedFields(t *testing.T) {
	b := bridgeFixture(t)
	ctx := t.Context()
	stale := store.BugCard{ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Description: "old", Reporter: "old", MeegleStoryID: "1", MeegleStoryName: "old"}
	addCard(t, b, stale)
	// Both requests read the same card before the full response arrives.
	save := func(detail meegle.WorkItemDetail) {
		t.Helper()
		detail.ProjectKey, detail.WorkItemID = stale.MeegleProjectKey, stale.MeegleWorkItemID
		if err := b.saveDetail(ctx, stale, detail, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	description := "new"
	full := meegle.WorkItemDetail{Description: &description, HasLinkedStory: true, LinkedStoryID: "2", LinkedStoryName: "new"}
	full.Reporter.Name = "Tester"
	save(full)
	before := b.changes()
	save(meegle.WorkItemDetail{})
	select {
	case <-before:
		t.Fatal("omitted fields triggered a board update")
	default:
	}
	empty := ""
	save(meegle.WorkItemDetail{Description: &empty})
	got, err := b.db.GetBugCard(ctx, stale.ID)
	if err != nil || got.Description != "" || got.Reporter != "Tester" || got.MeegleStoryID != "2" || got.MeegleStoryName != "new" {
		t.Fatalf("partial refresh: %+v, %v", got, err)
	}
}

func TestResolveUsesProjectCauseWhenOnlyDelayReasonIsUnfinished(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{
		ID: "bug", MeegleProjectKey: "frontend", MeegleWorkItemID: "42",
		ColumnStatus: store.ColumnPendingVerify, WorkspaceRoot: b.currentConfig().Projects[0].WorkspaceRoot,
	})
	var schemaReads, updates int
	b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args[:2], " ") {
		case "workflow list-state-required":
			return []byte(`{"data":{"form_items":[{"key":"delay"},{"key":"fix"}]}}`), nil, nil
		case "workitem meta-fields":
			if !strings.Contains(strings.Join(args, " "), "field_keys") {
				schemaReads++
			}
			return []byte(`{"data":{"list":[
				{"field_key":"delay","field_name":"延期原因","field_type":"multi-text"},
				{"field_key":"cause","field_name":"缺陷产生原因","field_type":"multi-text"},
				{"field_key":"fix","field_name":"解决方案","field_type":"multi-text"}
			]}}`), nil, nil
		case "workitem update":
			updates++
			assertWireJSON(t, []byte(args[len(args)-1]), `{
				"project_key":"frontend","work_item_id":"42","fields":[
					{"field_key":"cause","field_value":"race"},
					{"field_key":"fix","field_value":"lock"},
					{"field_key":"delay","field_value":"waiting for QA"}
				]
			}`)
		}
		return []byte(`{"data":{}}`), nil, nil
	}))
	got := responseAs[BugResolveFieldsResponse](t, request(t, b, "GET", "/api/bugs/resolve-fields?bugId=bug", "", 200))
	if len(got.Fields) != 3 || got.Fields[0].FieldKey != "cause" || got.Fields[1].FieldKey != "fix" ||
		got.Fields[2].FieldKey != "delay" || !got.Fields[2].Required {
		t.Fatalf("unexpected resolution fields: %+v", got)
	}
	const base = `{"bugId":"bug","rootCause":"race","solution":"lock","transitionId":"finish","replyInChat":false`
	post(t, b, "/api/bugs/resolve", base+"}", 400)
	post(t, b, "/api/bugs/resolve", base+`,"fields":[{"fieldKey":"delay","fieldValue":"waiting for QA"}]}`, 200)
	if schemaReads != 1 || updates != 1 {
		t.Fatalf("project schema reads = %d, updates = %d", schemaReads, updates)
	}
}
