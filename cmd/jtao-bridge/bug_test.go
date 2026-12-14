package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/server"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestBugShowFlags(t *testing.T) {
	onboardingFixture(t)
	// An unavailable Meegle CLI must still produce usable JSON and a successful exit.
	t.Setenv("PATH", t.TempDir())
	db, err := store.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	card := store.BugCard{ID: "bug_cli", SourceType: store.SourceMeegle, MeegleProjectKey: "web", MeegleWorkItemID: "42"}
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
			if got.Card.ID != card.ID || (got.Live != nil) != tc.wantComments {
				t.Fatalf("unexpected output: %s", out.String())
			}
			if got.Live != nil && (!strings.Contains(got.Live.Error, "meegle comment list") ||
				strings.Contains(got.Live.Error, "meegle workitem get") != tc.wantGet) {
				t.Fatalf("unexpected Meegle reads: %s", got.Live.Error)
			}
		})
	}
}
