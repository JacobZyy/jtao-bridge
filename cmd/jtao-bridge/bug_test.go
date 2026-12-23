package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/server"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestBugShowFlags(t *testing.T) {
	onboardingFixture(t)
	cfg := config.Default()
	cfg.Projects = []config.BugProjectConfig{{
		ID: "web", Name: "Store", MeegleProjectKey: "web", MeegleStoryID: "7", Enabled: true,
		RepoRole: config.RepoRoleFrontend, DeliveryMode: config.DeliveryModeLocalOnly,
	}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	wantRoot := filepath.Join(filepath.Dir(os.Getenv("JTAO_BRIDGE_CONFIG")), "stories", "story-7")
	// An unavailable Meegle CLI must still produce usable JSON and a successful exit.
	t.Setenv("PATH", t.TempDir())
	db, err := store.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	card := store.BugCard{ID: "bug_cli", SourceType: store.SourceMeegle, MeegleProjectKey: "web", MeegleWorkItemID: "42"}
	card.MatchedRepos = []store.BugMatchedRepo{
		{Name: "panel", RepoRole: "frontend", WorkspaceRoot: "/ui", Branch: "preview", Reason: "Renders the list"},
		{Name: "data", RepoRole: "backend", WorkspaceRoot: "/service", Reason: "Defines the response"},
	}
	if err := db.CreateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args                  []string
		wantGet, wantComments bool
	}{
		{[]string{"bug_cli"}, false, false},
		{[]string{"#42", "--with-comments"}, false, true},
		{[]string{"42", "--live"}, true, true},
		{[]string{"bug_cli", "--live", "--with-comments"}, true, true},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var out bytes.Buffer
			cmd := newRootCommand(nil)
			cmd.SetOut(&out)
			cmd.SetArgs(append([]string{"bug", "show"}, tc.args...))
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			var got server.BugContext
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Card.ID != card.ID || !slices.Equal(got.Card.MatchedRepos, card.MatchedRepos) || (got.Live != nil) != tc.wantComments || got.Project == nil ||
				got.Project.StoryWorkspaceRoot != wantRoot || !strings.Contains(out.String(), `"storyWorkspaceRoot"`) {
				t.Fatalf("unexpected output: %s", out.String())
			}
			if got.Live != nil && (!strings.Contains(got.Live.Error, "meegle comment list") ||
				strings.Contains(got.Live.Error, "meegle workitem get") != tc.wantGet) {
				t.Fatalf("unexpected Meegle reads: %s", got.Live.Error)
			}
		})
	}
	t.Run("text", func(t *testing.T) {
		var out bytes.Buffer
		cmd := newRootCommand(nil)
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"bug", "show", "bug_cli", "--text"})
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"storyWorkspaceRoot: " + wantRoot, card.ID, "matchedRepos:",
			"panel [frontend] /ui (preview) — Renders the list", "data [backend] /service — Defines the response"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("text output missing %q: %s", want, out.String())
			}
		}
	})
}

func TestBugLinkWorkItem(t *testing.T) {
	onboardingFixture(t)
	t.Setenv("PATH", t.TempDir())
	ctx := t.Context()
	db, err := store.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateBugCard(ctx, store.BugCard{ID: "bug", SourceType: store.SourceManual}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertBugThreadLink(ctx, store.BugThreadLink{
		BugID: "bug", EnvironmentID: "local", ThreadID: "t1", ProjectID: "web", Title: "Investigate",
	}); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newRootCommand(nil)
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"bug"}, args...))
		err := cmd.ExecuteContext(ctx)
		return out.String(), err
	}
	for _, args := range [][]string{
		{"link-workitem", "--bug-id", "bug", "--workspace", "/repo"},
		{"link-workitem", "--bug-id", "bug", "--workspace", " ", "--work-item-id", "wi"},
		{"link-workitem", "--bug-id", "unknown", "--workspace", "/repo", "--work-item-id", "wi"},
	} {
		if _, err := run(args...); err == nil {
			t.Errorf("expected error from %v", args)
		}
	}
	const workspace = "/repo with spaces"
	base := []string{"link-workitem", "--bug-id", "bug", "--workspace", workspace, "--work-item-id"}
	for _, args := range [][]string{{"wi1", "--title", "Fix layout"}, {"wi1"}, {"wi2"}} {
		out, err := run(append(base, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var card store.BugCardWithLinks
		if err := json.Unmarshal([]byte(out), &card); err != nil || card.ID != "bug" || len(card.LinkedThreads) != 1 ||
			len(card.LinkedWorkItems) == 0 || card.LinkedWorkItems[0].WorkspacePath != workspace || card.LinkedWorkItems[0].Title != "Fix layout" {
			t.Fatalf("link-workitem = %s, %v", out, err)
		}
	}
	out, err := run("show", "bug")
	if err != nil {
		t.Fatal(err)
	}
	var got server.BugContext
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Card.LinkedThreads) != 1 ||
		got.Card.LinkedThreads[0].ThreadID != "t1" || len(got.Card.LinkedWorkItems) != 2 || got.Card.LinkedWorkItems[1].WorkItemID != "wi2" {
		t.Fatalf("bug show = %s, %v", out, err)
	}
	out, err = run("show", "bug", "--text")
	if err != nil || strings.Contains(out, "matchedRepos") || !strings.Contains(out, "Thread: t1 [environment=local, project=web] Investigate") ||
		!strings.Contains(out, "Work item: wi1 Fix layout") || !strings.Contains(out, "Work item: wi2") {
		t.Fatalf("bug show --text = %q, %v", out, err)
	}
}

func TestBugRecordTriage(t *testing.T) {
	onboardingFixture(t)
	db, err := store.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateBugCard(t.Context(), store.BugCard{ID: "one", SourceType: store.SourceManual}); err != nil {
		t.Fatal(err)
	}
	run := func(stdin string, args ...string) store.BugCardWithLinks {
		t.Helper()
		var out bytes.Buffer
		cmd := newRootCommand(nil)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"bug", "record-triage", "one"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		var card store.BugCardWithLinks
		if err := json.Unmarshal(out.Bytes(), &card); err != nil {
			t.Fatal(err)
		}
		return card
	}
	got := run("", "--verdict", "needs_human", "--summary", "s", "--reason", "r", "--question", "a", "--question", "b", "--repo", "ui", "--repo", "api", "--evidence", "file:a", "--evidence", "file:b", "--root-cause-draft", "cause", "--solution-draft", "fix", "--handoff", "draft", "--column", "out_of_scope")
	if got.TriageSummary != "s" || got.BoundaryReason != "r" || got.ColumnStatus != "out_of_scope" || got.RootCauseDraft != "cause" || got.SolutionDraft != "fix" || got.HandoffDraft != "draft" || !slices.Equal(got.DecisionQuestions, []string{"a", "b"}) || !slices.Equal(got.EvidenceRefs, []string{"file:a", "file:b"}) || len(got.MatchedRepos) != 2 || got.MatchedRepos[1].Name != "api" {
		t.Fatalf("%+v", got)
	}
	path := filepath.Join(t.TempDir(), "result.json")
	if err := os.WriteFile(path, []byte(`{"boundaryVerdict":"in_scope_frontend","matchedRepos":[{"name":"ui","branch":"dev"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got = run("", "--json", path); got.SolutionDraft != "fix" || got.ColumnStatus != "needs_human" || len(got.MatchedRepos) != 1 || got.MatchedRepos[0].Branch != "dev" {
		t.Fatalf("%+v", got)
	}
	if got = run(`{"bugId":"one","boundaryVerdict":"out_of_scope_backend"}`, "--solution-draft=", "--json", "-"); got.RootCauseDraft != "cause" || got.SolutionDraft != "" || got.ColumnStatus != "out_of_scope" {
		t.Fatalf("%+v", got)
	}
}

func TestBugResolveRequiresBothValues(t *testing.T) {
	onboardingFixture(t)
	db, err := store.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateBugCard(t.Context(), store.BugCard{ID: "one", SourceType: store.SourceManual}); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) error {
		cmd := newRootCommand(nil)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"bug", "resolve", "one"}, args...))
		return cmd.Execute()
	}
	for _, args := range [][]string{{"--yes", "--root-cause", "cause"}, {"--yes", "--solution", "fix"}, {"--root-cause", "cause", "--solution", "fix"}} {
		if err := run(args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if err := run("--yes", "--root-cause", " cause ", "--solution", " fix "); err != nil {
		t.Fatal(err)
	}
	card, err := db.GetBugCard(t.Context(), "one")
	if err != nil || card.RootCauseFinal != "cause" || card.SolutionFinal != "fix" {
		t.Fatalf("%+v %v", card, err)
	}
}
