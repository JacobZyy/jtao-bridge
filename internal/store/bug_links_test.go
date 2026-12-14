package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestBugThreadLinkMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "board.db")
	s := openTestStore(t, path)
	// Simulate a board from before thread links, with an existing work item.
	_, err := s.db.ExecContext(ctx, "DROP TABLE bug_thread_links")
	requireNoError(t, err)
	requireNoError(t, s.CreateBugCard(ctx, BugCard{ID: "bug", SourceType: SourceManual}))
	item := BugWorkItemLink{BugID: "bug", WorkspacePath: "/repo", WorkItemID: "fix"}
	requireNoError(t, s.CreateBugWorkItemLink(ctx, item))
	requireNoError(t, s.Close())

	s = openTestStore(t, path)
	var columns string
	requireNoError(t, s.db.QueryRowContext(ctx,
		`SELECT group_concat(name, ',') FROM pragma_index_info('bug_thread_links_thread')`).Scan(&columns))
	assertEqual(t, columns, "environment_id,thread_id")
	board, err := s.ListBugBoard(ctx)
	requireNoError(t, err)
	assertEqual(t, len(board), 1)
	assertEqual(t, board[0].LinkedThreads, []BugThreadLink{})
	assertEqual(t, board[0].LinkedWorkItems, []BugWorkItemLink{item})

	created := time.Unix(1_700_000_000, 123_456_789).UTC()
	link := BugThreadLink{BugID: "bug", EnvironmentID: "local", ThreadID: "thread", ProjectID: "project", CreatedAt: created}
	requireNoError(t, s.UpsertBugThreadLink(ctx, link))
	update := BugThreadLink{BugID: "bug", EnvironmentID: "local", ThreadID: "thread", Title: "Investigate", UpdatedAt: created.Add(time.Minute)}
	requireNoError(t, s.UpsertBugThreadLink(ctx, update))
	update.UpdatedAt = time.Time{}
	requireNoError(t, s.UpsertBugThreadLink(ctx, update))
	requireNoError(t, s.Close())

	s = openTestStore(t, path)
	got, err := s.ListBugThreadLinks(ctx, link.BugID)
	requireNoError(t, err)
	link.Title, link.UpdatedAt = update.Title, created.Add(time.Minute)
	assertEqual(t, got, []BugThreadLink{link})
}

func TestBugBoardManyToManyLinks(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "board.db"))
	shared := BugThreadLink{BugID: "a", EnvironmentID: "dev", ThreadID: "one", Title: "Debug"}
	item := BugWorkItemLink{BugID: "a", WorkspacePath: "/repo", WorkItemID: "fix", Title: "Fix"}
	if err := s.UpsertBugThreadLink(ctx, shared); err == nil {
		t.Fatal("linked a thread to a missing card")
	}
	if err := s.UpsertBugWorkItemLink(ctx, item); err == nil {
		t.Fatal("linked a work item to a missing card")
	}
	for _, id := range []string{"a", "b", "empty"} {
		requireNoError(t, s.CreateBugCard(ctx, BugCard{ID: id, SourceType: SourceManual}))
	}
	remote, another, otherBug := shared, shared, shared
	remote.EnvironmentID, another.ThreadID, otherBug.BugID = "remote", "two", "b"
	for _, thread := range []BugThreadLink{remote, another, shared, otherBug, shared} {
		requireNoError(t, s.UpsertBugThreadLink(ctx, thread))
	}
	otherRepo, anotherItem, otherCard := item, item, item
	otherRepo.WorkspacePath, anotherItem.WorkItemID, otherCard.BugID = "/second", "review", "b"
	for _, link := range []BugWorkItemLink{otherRepo, anotherItem, item, otherCard, item} {
		requireNoError(t, s.UpsertBugWorkItemLink(ctx, link))
	}
	item.State, item.Branch, item.CommitHash = "done", "fix/one", "abc123"
	requireNoError(t, s.UpsertBugWorkItemLink(ctx, item))
	requireNoError(t, s.UpsertBugWorkItemLink(ctx, BugWorkItemLink{
		BugID: "a", WorkspacePath: "/repo", WorkItemID: "fix", Title: "Updated",
	}))
	item.Title = "Updated"

	board, err := s.ListBugCardsWithLinks(ctx)
	requireNoError(t, err)
	assertEqual(t, len(board), 3)
	assertEqual(t, board[0].LinkedWorkItems, []BugWorkItemLink{item, anotherItem, otherRepo})
	assertEqual(t, board[1].LinkedWorkItems, []BugWorkItemLink{otherCard})
	assertEqual(t, board[2].LinkedWorkItems, []BugWorkItemLink{})
	assertEqual(t, board[2].LinkedThreads, []BugThreadLink{})
	threads, err := s.ListBugThreadLinks(ctx, "a")
	requireNoError(t, err)
	assertEqual(t, len(threads), 3)
	assertEqual(t, board[0].LinkedThreads, threads)
	for i, want := range []BugThreadLink{shared, another, remote} {
		if threads[i].CreatedAt.IsZero() || threads[i].UpdatedAt != threads[i].CreatedAt {
			t.Fatalf("unexpected timestamps for %+v", threads[i])
		}
		want.CreatedAt, want.UpdatedAt = threads[i].CreatedAt, threads[i].UpdatedAt
		assertEqual(t, threads[i], want)
	}
	assertEqual(t, len(board[1].LinkedThreads), 1)
	assertEqual(t, board[1].LinkedThreads[0].BugID, "b")

	requireNoError(t, s.DeleteBugThreadLink(ctx, "a", "dev", "one"))
	requireNoRows(t, s.DeleteBugThreadLink(ctx, "a", "dev", "one"))
	requireNoError(t, s.DeleteBugWorkItemLink(ctx, "a", "/repo", "fix"))
	remaining, err := s.ListBugThreadLinks(ctx, "a")
	requireNoError(t, err)
	assertEqual(t, remaining, threads[1:])
	items, err := s.ListBugWorkItemLinks(ctx, "a")
	requireNoError(t, err)
	assertEqual(t, items, []BugWorkItemLink{anotherItem, otherRepo})
	requireNoError(t, s.DeleteBugCard(ctx, "a"))
	remaining, err = s.ListBugThreadLinks(ctx, "a")
	requireNoError(t, err)
	assertEqual(t, remaining, []BugThreadLink{})
	remaining, err = s.ListBugThreadLinks(ctx, "b")
	requireNoError(t, err)
	assertEqual(t, remaining, board[1].LinkedThreads)
	items, err = s.ListBugWorkItemLinks(ctx, "b")
	requireNoError(t, err)
	assertEqual(t, items, []BugWorkItemLink{otherCard})
}
