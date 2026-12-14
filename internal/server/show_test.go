package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestShowBugLocalAndMeegleIDs(t *testing.T) {
	b := bridgeFixture(t)
	cfg := b.currentConfig()
	project := b.ListProjects()[0]
	project.MeegleStoryID, project.MeegleStoryName, project.MeegleStoryURL = "42", "Checkout", checkoutStoryURL
	project.TargetBranch = "release/checkout"
	project.BoundRepos = []config.BoundRepo{{Name: "web", WorkspaceRoot: project.WorkspaceRoot, Branch: project.TargetBranch}}
	disabled, other := project, project
	disabled.ID, disabled.Enabled = "disabled", false
	other.ID, other.WorkspaceRoot, other.MeegleStoryID = "other", "/other", "43"
	cfg.Projects = []config.BugProjectConfig{disabled, other, project}
	b.config.Store(&cfg)
	card := store.BugCard{
		ID: "bug_checkout", SourceType: store.SourceMeegle, MeegleProjectKey: project.MeegleProjectKey,
		MeegleWorkItemID: "7207335809", WorkspaceRoot: project.WorkspaceRoot,
		Description: `![before](https://img.test/a.png)
			<img alt="after" src="https://img.test/b?a=1&amp;b=2">
			![](https://img.test/b?a=1&b=2) <IMG SRC='https://img.test/a.png'>
			![screen](https://img.test/c(1).png "title")
			[link](https://example.com) <img data-src="https://img.test/skip"> ![](file:///tmp/local)`,
	}
	addCard(t, b, card)
	link := store.BugWorkItemLink{BugID: card.ID, WorkspacePath: card.WorkspaceRoot, WorkItemID: "fix-1", Branch: "fix/checkout"}
	if err := b.db.CreateBugWorkItemLink(t.Context(), link); err != nil {
		t.Fatal(err)
	}
	wantImages := []string{"https://img.test/a.png", "https://img.test/b?a=1&b=2", "https://img.test/c(1).png"}
	stories := filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_CONFIG")), "stories")
	project.StoryWorkspaceRoot = filepath.Join(stories, "story-42")
	for _, id := range []string{"  bug_checkout ", " #7207335809\n", "7207335809"} {
		got, err := b.ShowBug(t.Context(), ShowBugRequest{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if got.Card.ID != card.ID || !slices.Equal(got.Card.LinkedWorkItems, []store.BugWorkItemLink{link}) || got.Live != nil {
			t.Fatalf("ShowBug(%q) = %+v", id, got)
		}
		if !reflect.DeepEqual(got.Project, &project) {
			t.Fatalf("ShowBug(%q) project = %+v", id, got.Project)
		}
		if !strings.Contains(got.Text(), "storyWorkspaceRoot: "+project.StoryWorkspaceRoot) {
			t.Fatalf("ShowBug(%q) text = %q", id, got.Text())
		}
		if !slices.Equal(got.ImageURLs, wantImages) {
			t.Fatalf("ShowBug(%q) images = %q", id, got.ImageURLs)
		}
	}
	if _, err := os.Stat(filepath.Join(stories, "story-43")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected workspace for unrelated project, stat error = %v", err)
	}
}

func TestShowBugLookupPrecedenceAndAmbiguity(t *testing.T) {
	b := bridgeFixture(t)
	for _, key := range []string{"web", "app"} {
		addCard(t, b, store.BugCard{ID: "bug_" + key, MeegleProjectKey: key, MeegleWorkItemID: "42"})
	}
	if _, err := b.ShowBug(t.Context(), ShowBugRequest{ID: "#42"}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous lookup error = %v", err)
	}
	addCard(t, b, store.BugCard{ID: "42"})
	got, err := b.ShowBug(t.Context(), ShowBugRequest{ID: "#42", Live: true})
	if err != nil || got.Card.ID != "42" || got.Project != nil || got.Live != nil || got.ImageURLs == nil {
		t.Fatalf("local ID should win, got %+v, err = %v", got, err)
	}
	for _, id := range []string{"missing", " # "} {
		if _, err := b.ShowBug(t.Context(), ShowBugRequest{ID: id}); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("ShowBug(%q) error = %v, want sql.ErrNoRows", id, err)
		}
	}
}

func TestShowBugProjectFallbacks(t *testing.T) {
	b := bridgeFixture(t)
	cfg := b.currentConfig()
	chat := cfg.Projects[0]
	chat.ID, chat.MeegleProjectKey, chat.FeishuChatIDs = "chat", "other", []string{"oc_team"}
	cfg.Projects = append([]config.BugProjectConfig{chat}, cfg.Projects...)
	b.config.Store(&cfg)
	for _, tc := range []struct{ key, want string }{{"frontend", "web"}, {"", "chat"}} {
		addCard(t, b, store.BugCard{ID: tc.want, MeegleProjectKey: tc.key, SourceChatID: "oc_team"})
		got, err := b.ShowBug(t.Context(), ShowBugRequest{ID: tc.want, WithComments: true})
		if err != nil || got.Project == nil || got.Project.ID != tc.want || got.Live != nil {
			t.Errorf("key %q: got project %+v, live %+v, err %v", tc.key, got.Project, got.Live, err)
		}
		data, err := json.Marshal(got)
		if err != nil || strings.Contains(string(data), "storyWorkspaceRoot") || strings.Contains(got.Text(), "storyWorkspaceRoot") {
			t.Errorf("unexpected story workspace in %s or %q, %v", data, got.Text(), err)
		}
	}
}

func TestShowBugMeegleReads(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug_1", MeegleProjectKey: "frontend", MeegleWorkItemID: "42", Title: "Stored title"})
	const workItem = `{"name":"Current title","id":9007199254740993}`
	const comments = `[{"text":"Reproduced"}]`
	for _, tc := range []struct {
		name               string
		live, withComments bool
		failGet, failList  bool
	}{
		{name: "local only"},
		{name: "comments only", withComments: true},
		{name: "live", live: true},
		{name: "both flags", live: true, withComments: true},
		{name: "get failed", live: true, failGet: true},
		{name: "list failed", live: true, failList: true},
		{name: "both failed", live: true, failGet: true, failList: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			b.meegle = meegle.New("", testRunner(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				var item meegle.WorkItemRef
				if err := json.Unmarshal([]byte(args[len(args)-1]), &item); err != nil || item.ProjectKey != "frontend" || item.WorkItemID != "42" {
					t.Fatalf("unexpected Meegle parameters %v", args)
				}
				op := strings.Join(args[:2], " ")
				calls = append(calls, op)
				switch op {
				case "workitem get":
					if tc.failGet {
						return []byte(`{"error":{"message":"get denied"}}`), nil, nil
					}
					return []byte(`{"data":` + workItem + `}`), nil, nil
				case "comment list":
					if tc.failList {
						return nil, nil, errors.New("list unavailable")
					}
					return []byte(`{"data":` + comments + `}`), nil, nil
				default:
					t.Fatalf("unexpected Meegle command %v", args)
					return nil, nil, nil
				}
			}))
			got, err := b.ShowBug(t.Context(), ShowBugRequest{ID: "42", Live: tc.live, WithComments: tc.withComments})
			if err != nil || got.Card.ID != "bug_1" || got.Card.Title != "Stored title" {
				t.Fatalf("lost local card: %+v, err = %v", got, err)
			}
			if !tc.live && !tc.withComments {
				if got.Live != nil || len(calls) != 0 {
					t.Fatalf("unexpected live data %+v or calls %v", got.Live, calls)
				}
				return
			}
			wantCalls := []string{"comment list"}
			if tc.live {
				wantCalls = []string{"workitem get", "comment list"}
			}
			if !slices.Equal(calls, wantCalls) || got.Live == nil {
				t.Fatalf("calls = %v, live = %+v", calls, got.Live)
			}
			var wantItem, wantComments string
			if tc.live && !tc.failGet {
				wantItem = workItem
			}
			if !tc.failList {
				wantComments = comments
			}
			if string(got.Live.WorkItem) != wantItem || string(got.Live.Comments) != wantComments {
				t.Errorf("work item = %s, comments = %s", got.Live.WorkItem, got.Live.Comments)
			}
			if strings.Contains(got.Live.Error, "get denied") != tc.failGet ||
				strings.Contains(got.Live.Error, "list unavailable") != tc.failList ||
				(got.Live.Error != "") != (tc.failGet || tc.failList) {
				t.Errorf("unexpected live error %q", got.Live.Error)
			}
		})
	}
}
