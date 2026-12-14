package store

import (
	"path/filepath"
	"testing"
)

func TestUpstreamReassignment(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bugs.db"))
	ctx := t.Context()
	card := BugCard{
		ID: "bug", SourceType: SourceMeegle, ColumnStatus: ColumnFixing, BoundaryVerdict: BoundaryFrontendLocal,
		BoundaryReason: "local finding", ExternalSyncStatus: SyncFailed, ExternalSyncError: "stale",
		ResolutionReasonDraft: "draft", WorkspaceRoot: "/workspace",
	}
	requireNoError(t, s.CreateBugCard(ctx, card))
	changed, err := s.MarkBugReassignedFromUpstream(ctx, card.ID, "  已转派给 Alex\n")
	requireNoError(t, err)
	assertEqual(t, changed, true)
	first, err := s.GetBugCard(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, first.ColumnStatus, ColumnOutOfScope)
	assertEqual(t, first.BoundaryVerdict, BoundaryOutOfScopeBackend)
	assertEqual(t, first.BoundaryReason, "已转派给 Alex")
	assertEqual(t, first.ExternalSyncStatus, SyncSynced)
	assertEqual(t, first.ExternalSyncError, "")

	changed, err = s.MarkBugReassignedFromUpstream(ctx, card.ID, "已转派给 Alex")
	requireNoError(t, err)
	assertEqual(t, changed, false)
	repeated, err := s.GetBugCard(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, repeated, first)
	changed, err = s.MarkBugReassignedFromUpstream(ctx, card.ID, "已转派给 Taylor")
	requireNoError(t, err)
	assertEqual(t, changed, true)

	changed, err = s.ReopenReassignedBugFromUpstream(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, changed, true)
	got, err := s.GetBugCard(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, got.ColumnStatus, ColumnTriaging)
	assertEqual(t, got.BoundaryVerdict, BoundaryUnknown)
	assertEqual(t, got.BoundaryReason, "")
	assertEqual(t, got.ExternalSyncStatus, SyncNotSynced)
	assertEqual(t, got.ResolutionReasonDraft, card.ResolutionReasonDraft)
	assertEqual(t, got.WorkspaceRoot, card.WorkspaceRoot)
	changed, err = s.ReopenReassignedBugFromUpstream(ctx, card.ID)
	requireNoError(t, err)
	assertEqual(t, changed, false)
}

func TestUpstreamChangesRespectLocalStateAndResolutionClaim(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bugs.db"))
	ctx := t.Context()
	for _, card := range []BugCard{
		{ID: "local", ColumnStatus: ColumnOutOfScope, ExternalSyncStatus: SyncNotSynced},
		{ID: "synced", ColumnStatus: ColumnResolved, ExternalSyncStatus: SyncSynced},
		{ID: "failed", ColumnStatus: ColumnResolved, ExternalSyncStatus: SyncFailed, ExternalSyncError: "failed"},
	} {
		card.SourceType = SourceMeegle
		requireNoError(t, s.CreateBugCard(ctx, card))
		changed, err := s.ReopenReassignedBugFromUpstream(ctx, card.ID)
		requireNoError(t, err)
		assertEqual(t, changed, false)
		if card.ColumnStatus == ColumnResolved {
			changed, err = s.MarkBugReassignedFromUpstream(ctx, card.ID, "ignored")
			requireNoError(t, err)
			assertEqual(t, changed, false)
		}
		if card.ExternalSyncStatus == SyncSynced {
			requireNoRows(t, s.StartBugResolution(ctx, card.ID))
			continue
		}
		requireNoError(t, s.StartBugResolution(ctx, card.ID))
		requireNoRows(t, s.StartBugResolution(ctx, card.ID))
		changed, err = s.MarkBugReassignedFromUpstream(ctx, card.ID, "ignored")
		requireNoError(t, err)
		assertEqual(t, changed, false)
		got, err := s.GetBugCard(ctx, card.ID)
		requireNoError(t, err)
		assertEqual(t, got.ColumnStatus, card.ColumnStatus)
		assertEqual(t, got.ExternalSyncStatus, SyncInProgress)
		assertEqual(t, got.ExternalSyncError, "")
	}
}
