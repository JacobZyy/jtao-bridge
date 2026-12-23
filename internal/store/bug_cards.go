package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

type SourceType string

const (
	SourceLarkIM SourceType = "lark_im"
	SourceMeegle SourceType = "meegle"
	SourceManual SourceType = "manual"
)

type ColumnStatus string

const (
	ColumnTriaging      ColumnStatus = "triaging"
	ColumnFixing        ColumnStatus = "fixing"
	ColumnNeedsHuman    ColumnStatus = "needs_human"
	ColumnOutOfScope    ColumnStatus = "out_of_scope"
	ColumnPendingVerify ColumnStatus = "pending_verify"
	ColumnResolved      ColumnStatus = "resolved"
)

type BoundaryVerdict string

const (
	BoundaryFrontendLocal     BoundaryVerdict = "frontend_local"
	BoundaryOutOfScopeBackend BoundaryVerdict = "out_of_scope_backend"
	BoundaryNeedsHuman        BoundaryVerdict = "needs_human"
	BoundaryUnknown           BoundaryVerdict = "unknown"
)

type ExternalSyncStatus string

const (
	SyncNotSynced  ExternalSyncStatus = "not_synced"
	SyncInProgress ExternalSyncStatus = "syncing"
	SyncSynced     ExternalSyncStatus = "synced"
	SyncFailed     ExternalSyncStatus = "sync_failed"
)

type BugMatchedRepo struct {
	Name          string          `json:"name"`
	WorkspaceRoot string          `json:"workspaceRoot"`
	Branch        string          `json:"branch"`
	RepoRole      config.RepoRole `json:"repoRole"`
	Reason        string          `json:"reason"`
}

// BugCard holds the card data independently of its work item and thread links.
type BugCard struct {
	AssistOnly            bool               `json:"assistOnly"`
	CurrentOperatorNames  []string           `json:"currentOperatorNames"`
	ID                    string             `json:"id"`
	SourceType            SourceType         `json:"sourceType"`
	SourceChatID          string             `json:"sourceChatId"`
	SourceMessageID       string             `json:"sourceMessageId"`
	MeegleProjectKey      string             `json:"meegleProjectKey"`
	MeegleStoryID         string             `json:"meegleStoryId"`
	MeegleStoryName       string             `json:"meegleStoryName"`
	ProjectID             string             `json:"projectId"`
	MeegleWorkItemID      string             `json:"meegleWorkItemId"`
	MeegleURL             string             `json:"meegleUrl"`
	Title                 string             `json:"title"`
	Description           string             `json:"description"`
	Reporter              string             `json:"reporter"`
	ColumnStatus          ColumnStatus       `json:"columnStatus"`
	BoundaryVerdict       BoundaryVerdict    `json:"boundaryVerdict"`
	BoundaryReason        string             `json:"boundaryReason"`
	TriageSummary         string             `json:"triageSummary"`
	EvidenceRefs          []string           `json:"evidenceRefs"`
	HandoffDraft          string             `json:"handoffDraft"`
	DecisionQuestions     []string           `json:"decisionQuestions"`
	VerifyGuide           string             `json:"verifyGuide"`
	RootCauseDraft        string             `json:"rootCauseDraft"`
	SolutionDraft         string             `json:"solutionDraft"`
	RootCauseFinal        string             `json:"rootCauseFinal"`
	SolutionFinal         string             `json:"solutionFinal"`
	ResolutionReasonFinal string             `json:"resolutionReasonFinal,omitempty"`
	ExternalSyncStatus    ExternalSyncStatus `json:"externalSyncStatus"`
	ExternalSyncError     string             `json:"externalSyncError"`
	WorkspaceRoot         string             `json:"workspaceRoot"`
	MatchedRepos          []BugMatchedRepo   `json:"matchedRepos"`
	CreatedAt             time.Time          `json:"createdAt"`
	UpdatedAt             time.Time          `json:"updatedAt"`
}

func (card *BugCard) normalizeArrays() {
	if card.CurrentOperatorNames == nil {
		card.CurrentOperatorNames = []string{}
	}
	if card.MatchedRepos == nil {
		card.MatchedRepos = []BugMatchedRepo{}
	}
}

type bugCardJSON BugCard

func (card BugCard) MarshalJSON() ([]byte, error) {
	card.normalizeArrays()
	return json.Marshal(bugCardJSON(card))
}

const cardFields = `source_type, source_chat_id, source_message_id,
    meegle_project_key, meegle_story_id, meegle_story_name, project_id,
    meegle_work_item_id, meegle_url, title, description, reporter,
    column_status, boundary_verdict, boundary_reason, triage_summary,
    evidence_refs, handoff_draft, decision_questions, verify_guide,
    root_cause_draft, solution_draft, root_cause_final, solution_final, external_sync_status, external_sync_error, workspace_root, matched_repos, assist_only, operator_names`
const cardPlaceholders = `?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`

// Legacy combined text is display-only for cards resolved before the split.
const cardColumns = `id, ` + cardFields + `, created_at, updated_at,
    CASE WHEN column_status='resolved' AND root_cause_final='' AND solution_final='' THEN resolution_reason_final ELSE '' END`
const insertCard = `INSERT INTO bug_cards (` + cardFields + `, created_at, updated_at, id, resolution_reason_draft, resolution_reason_final)
        VALUES (` + cardPlaceholders + `, ?, ?, ?, '', '')`
const updateCard = `UPDATE bug_cards SET (` + cardFields + `, updated_at) = (` + cardPlaceholders + `, ?) WHERE id = ?`
const mutableCardCondition = ` AND assist_only = 0 AND column_status <> ? AND external_sync_status <> ?`

func (s *Store) CreateBugCard(ctx context.Context, card BugCard) error {
	if card.ColumnStatus == "" {
		card.ColumnStatus = ColumnTriaging
	}
	if card.BoundaryVerdict == "" {
		card.BoundaryVerdict = BoundaryUnknown
	}
	if card.ExternalSyncStatus == "" {
		card.ExternalSyncStatus = SyncNotSynced
	}
	createdAt, updatedAt := createTimestamps(card.CreatedAt, card.UpdatedAt)
	_, err := s.db.ExecContext(ctx, insertCard, append(cardArgs(card), createdAt, updatedAt, card.ID)...)
	return err
}

func (s *Store) GetBugCard(ctx context.Context, id string) (BugCard, error) {
	return scanBugCard(s.db.QueryRowContext(ctx, `SELECT `+cardColumns+` FROM bug_cards WHERE id = ?`, id))
}

func (s *Store) GetBugCardByMeegleWorkItem(ctx context.Context, projectKey, workItemID string) (BugCard, error) {
	return scanBugCard(s.db.QueryRowContext(ctx, `SELECT `+cardColumns+` FROM bug_cards
        WHERE meegle_project_key = ? AND meegle_work_item_id = ?
          AND meegle_project_key <> '' AND meegle_work_item_id <> ''`, projectKey, workItemID))
}

// GetBugCardByMeegleID looks across spaces. A work item ID is unique only within a project.
func (s *Store) GetBugCardByMeegleID(ctx context.Context, workItemID string) (BugCard, error) {
	if workItemID == "" {
		return BugCard{}, sql.ErrNoRows
	}
	cards, err := queryAll(ctx, s.db, scanBugCard, `SELECT `+cardColumns+` FROM bug_cards
        WHERE meegle_work_item_id = ? LIMIT 2`, workItemID)
	if err != nil {
		return BugCard{}, err
	}
	switch len(cards) {
	case 0:
		return BugCard{}, sql.ErrNoRows
	case 1:
		return cards[0], nil
	default:
		return BugCard{}, fmt.Errorf("ambiguous Meegle work item ID %q across projects, use a local bug ID", workItemID)
	}
}

func (s *Store) ListBugCards(ctx context.Context) ([]BugCard, error) {
	return queryAll(ctx, s.db, scanBugCard, `SELECT `+cardColumns+` FROM bug_cards ORDER BY created_at, id`)
}

// BugCardWithLinks is the board's read model. Both link collections serialize as arrays.
type BugCardWithLinks struct {
	BugCard
	LinkedWorkItems []BugWorkItemLink `json:"linkedWorkItems"`
	LinkedThreads   []BugThreadLink   `json:"linkedThreads"`
}

// Override the embedded card's marshaler so linked records stay in the response.
func (card BugCardWithLinks) MarshalJSON() ([]byte, error) {
	card.normalizeArrays()
	return json.Marshal(struct {
		bugCardJSON
		LinkedWorkItems []BugWorkItemLink `json:"linkedWorkItems"`
		LinkedThreads   []BugThreadLink   `json:"linkedThreads"`
	}{bugCardJSON(card.BugCard), card.LinkedWorkItems, card.LinkedThreads})
}

func (s *Store) ListBugCardsWithLinks(ctx context.Context) ([]BugCardWithLinks, error) {
	return s.ListBugBoard(ctx)
}

// ListBugBoard reads both link sets in the same snapshot without multiplying rows per card.
func (s *Store) ListBugBoard(ctx context.Context) ([]BugCardWithLinks, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cards, err := queryAll(ctx, tx, scanBugCard, `SELECT `+cardColumns+` FROM bug_cards ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	links, err := queryAll(ctx, tx, scanBugWorkItemLink, `SELECT `+linkColumns+` FROM bug_workitem_links ORDER BY bug_id, workspace_path, work_item_id`)
	if err != nil {
		return nil, err
	}
	threads, err := queryAll(ctx, tx, scanBugThreadLink, `SELECT `+threadLinkColumns+` FROM bug_thread_links ORDER BY bug_id, environment_id, thread_id`)
	if err != nil {
		return nil, err
	}
	workItemsByCard := make(map[string][]BugWorkItemLink)
	for _, link := range links {
		workItemsByCard[link.BugID] = append(workItemsByCard[link.BugID], link)
	}
	threadsByCard := make(map[string][]BugThreadLink)
	for _, thread := range threads {
		threadsByCard[thread.BugID] = append(threadsByCard[thread.BugID], thread)
	}
	board := make([]BugCardWithLinks, 0, len(cards))
	for _, card := range cards {
		board = append(board, NewBugCardWithLinks(card, workItemsByCard[card.ID], threadsByCard[card.ID]))
	}
	return board, tx.Commit()
}

func NewBugCardWithLinks(card BugCard, links []BugWorkItemLink, threads []BugThreadLink) BugCardWithLinks {
	card.normalizeArrays()
	if card.EvidenceRefs == nil {
		card.EvidenceRefs = []string{}
	}
	if card.DecisionQuestions == nil {
		card.DecisionQuestions = []string{}
	}
	if links == nil {
		links = []BugWorkItemLink{}
	}
	if threads == nil {
		threads = []BugThreadLink{}
	}
	return BugCardWithLinks{BugCard: card, LinkedWorkItems: links, LinkedThreads: threads}
}

// UpsertMeegleBugCard refreshes imported fields without overwriting local workflow state.
func (s *Store) UpsertMeegleBugCard(ctx context.Context, card BugCard) (created, updated bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()
	createdAt, updatedAt := createTimestamps(card.CreatedAt, card.UpdatedAt)
	insert, err := tx.ExecContext(ctx, insertCard+`
        ON CONFLICT (meegle_project_key, meegle_work_item_id)
        WHERE meegle_project_key <> '' AND meegle_work_item_id <> '' DO NOTHING`,
		append(cardArgs(card), createdAt, updatedAt, card.ID)...)
	if err != nil {
		return false, false, err
	}
	count, err := insert.RowsAffected()
	if err != nil {
		return false, false, err
	}
	if count != 0 {
		return true, false, tx.Commit()
	}
	refresh, err := tx.ExecContext(ctx, `UPDATE bug_cards
        SET title = ?, description = ?, reporter = ?, meegle_url = ?, updated_at = ?
        WHERE meegle_project_key = ? AND meegle_work_item_id = ? AND source_type = 'meegle'
          AND (title <> ? OR description <> ? OR reporter <> ? OR meegle_url <> ?)`,
		card.Title, card.Description, card.Reporter, card.MeegleURL, updatedAt, card.MeegleProjectKey, card.MeegleWorkItemID,
		card.Title, card.Description, card.Reporter, card.MeegleURL)
	if err != nil {
		return false, false, err
	}
	count, err = refresh.RowsAffected()
	if err != nil {
		return false, false, err
	}
	storyChanged, err := refreshBugStory(ctx, tx, card, updatedAt)
	if err != nil {
		return false, false, err
	}
	// Ownership and workflow change together. A promotion must be eligible
	// for normal triage even if this card had already been classified before.
	card.normalizeArrays()
	assignment, err := tx.ExecContext(ctx, `UPDATE bug_cards SET
        assist_only=?1, operator_names=?2, updated_at=?3,
        column_status=CASE WHEN assist_only<>?1 THEN 'triaging' ELSE column_status END,
        boundary_verdict=CASE WHEN assist_only<>?1 THEN 'unknown' ELSE boundary_verdict END,
        boundary_reason=CASE WHEN assist_only<>?1 THEN '' ELSE boundary_reason END,
        external_sync_status=CASE WHEN assist_only<>?1 THEN 'not_synced' ELSE external_sync_status END,
        external_sync_error=CASE WHEN assist_only<>?1 THEN '' ELSE external_sync_error END,
        root_cause_final=CASE WHEN assist_only<>?1 THEN '' ELSE root_cause_final END,
        solution_final=CASE WHEN assist_only<>?1 THEN '' ELSE solution_final END,
        resolution_reason_final=CASE WHEN assist_only<>?1 THEN '' ELSE resolution_reason_final END
        WHERE meegle_project_key=?4 AND meegle_work_item_id=?5 AND external_sync_status<>'syncing'
        AND (assist_only<>?1 OR operator_names<>?2)`, card.AssistOnly, jsonStrings(card.CurrentOperatorNames), updatedAt, card.MeegleProjectKey, card.MeegleWorkItemID)
	if err != nil {
		return false, false, err
	}
	assigned, err := assignment.RowsAffected()
	if err != nil {
		return false, false, err
	}
	return false, count != 0 || storyChanged || assigned != 0, tx.Commit()
}

// UpdateBugStory also applies to linked IM reports and status-only snapshots.
// Never replace the local report or workflow when refreshing its attribution.
func (s *Store) UpdateBugStory(ctx context.Context, card BugCard) (bool, error) {
	return refreshBugStory(ctx, s.db, card, time.Now().UTC())
}

func refreshBugStory(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, card BugCard, updatedAt time.Time) (bool, error) {
	// Some spaces cannot project the linked story. Missing data must not
	// erase a known link or match other cards without a work item.
	if card.MeegleStoryID == "" || card.MeegleProjectKey == "" || card.MeegleWorkItemID == "" {
		return false, nil
	}
	result, err := db.ExecContext(ctx, `UPDATE bug_cards
        SET meegle_story_id = ?, meegle_story_name = ?, project_id = ?, updated_at = ?
        WHERE meegle_project_key = ? AND meegle_work_item_id = ?
          AND (meegle_story_id <> ? OR meegle_story_name <> ? OR project_id <> ?)`,
		card.MeegleStoryID, card.MeegleStoryName, card.ProjectID, updatedAt, card.MeegleProjectKey, card.MeegleWorkItemID,
		card.MeegleStoryID, card.MeegleStoryName, card.ProjectID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

func (s *Store) UpdateBugCard(ctx context.Context, card BugCard) error {
	return s.execExisting(ctx, updateCard,
		append(cardArgs(card), time.Now().UTC(), card.ID)...)
}

// BindMissingBugWorkspace preserves findings recorded while a story was being resolved.
func (s *Store) BindMissingBugWorkspace(ctx context.Context, id, workspace string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE bug_cards SET workspace_root=?, updated_at=?
WHERE id=? AND workspace_root='' AND assist_only=0 AND external_sync_status<>'syncing'
AND column_status IN ('triaging','needs_human')`, workspace, time.Now().UTC(), id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

// UpdateMutableBugCard keeps stale writes from other bridge processes from overwriting a resolution.
func (s *Store) UpdateMutableBugCard(ctx context.Context, card BugCard) error {
	return s.execExisting(ctx, updateCard+mutableCardCondition,
		append(cardArgs(card), time.Now().UTC(), card.ID, ColumnResolved, SyncInProgress)...)
}

// SetBugFixSyncError only updates the warning. Another process may have
// refreshed the card or claimed resolution during the Meegle call.
func (s *Store) SetBugFixSyncError(ctx context.Context, id, detail string) error {
	return s.execExisting(ctx, `UPDATE bug_cards SET external_sync_error = ?, updated_at = ?
        WHERE id = ? AND column_status = ? AND external_sync_status <> ?`,
		detail, time.Now().UTC(), id, ColumnFixing, SyncInProgress)
}

// StartBugResolution claims a card before an approved write can reach Meegle or Feishu.
func (s *Store) StartBugResolution(ctx context.Context, id string) error {
	return s.execExisting(ctx, `UPDATE bug_cards SET external_sync_status = ?, external_sync_error = '', updated_at = ?
        WHERE id = ? AND assist_only = 0 AND external_sync_status <> ? AND (column_status <> ? OR external_sync_status = ?)`,
		SyncInProgress, time.Now().UTC(), id, SyncInProgress, ColumnResolved, SyncFailed)
}

func (s *Store) FinishBugResolution(ctx context.Context, card BugCard) error {
	return s.execExisting(ctx, `UPDATE bug_cards
        SET column_status = ?, external_sync_status = ?, external_sync_error = ?, root_cause_final = ?, solution_final = ?, updated_at = ?
        WHERE id = ? AND external_sync_status = ?`,
		ColumnResolved, card.ExternalSyncStatus, card.ExternalSyncError, card.RootCauseFinal, card.SolutionFinal, time.Now().UTC(), card.ID, SyncInProgress)
}

func (s *Store) MarkBugResolvedFromUpstream(ctx context.Context, id string) (bool, error) {
	count, err := s.changedRows(ctx, `UPDATE bug_cards
        SET column_status = ?, external_sync_status = ?, external_sync_error = '',
            updated_at = ?
        WHERE id = ? AND external_sync_status <> ? AND (column_status <> ? OR external_sync_status = ?)`,
		ColumnResolved, SyncSynced, time.Now().UTC(), id, SyncInProgress, ColumnResolved, SyncFailed)
	return count > 0, err
}

func (s *Store) ReopenBugFromUpstream(ctx context.Context, id string) (bool, error) {
	count, err := s.changedRows(ctx, `UPDATE bug_cards
        SET column_status = ?, boundary_verdict = ?, external_sync_status = ?, external_sync_error = '',
            root_cause_final = '', solution_final = '', resolution_reason_final = '', updated_at = ?
        WHERE id = ? AND column_status = ? AND external_sync_status <> ?`,
		ColumnTriaging, BoundaryUnknown, SyncNotSynced, time.Now().UTC(), id, ColumnResolved, SyncInProgress)
	return count > 0, err
}

func (s *Store) MarkBugReassignedFromUpstream(ctx context.Context, id, reason string) (bool, error) {
	reason = strings.TrimSpace(reason)
	count, err := s.changedRows(ctx, `UPDATE bug_cards
        SET column_status = ?, boundary_verdict = ?, boundary_reason = ?,
            external_sync_status = ?, external_sync_error = '', updated_at = ?
        WHERE id = ?`+mutableCardCondition+`
          AND (column_status <> ? OR external_sync_status <> ? OR boundary_reason <> ?)`,
		ColumnOutOfScope, BoundaryOutOfScopeBackend, reason, SyncSynced, time.Now().UTC(),
		id, ColumnResolved, SyncInProgress, ColumnOutOfScope, SyncSynced, reason)
	return count > 0, err
}

func (s *Store) ReopenReassignedBugFromUpstream(ctx context.Context, id string) (bool, error) {
	count, err := s.changedRows(ctx, `UPDATE bug_cards
        SET column_status = ?, boundary_verdict = ?, boundary_reason = '',
            external_sync_status = ?, external_sync_error = '', updated_at = ?
        WHERE id = ? AND column_status = ? AND external_sync_status = ?`,
		ColumnTriaging, BoundaryUnknown, SyncNotSynced, time.Now().UTC(), id, ColumnOutOfScope, SyncSynced)
	return count > 0, err
}

func (s *Store) DeleteBugCard(ctx context.Context, id string) error {
	return s.execExisting(ctx, `DELETE FROM bug_cards WHERE id = ?`, id)
}

func cardArgs(card BugCard) []any {
	card.normalizeArrays()
	return []any{
		card.SourceType, card.SourceChatID, card.SourceMessageID,
		card.MeegleProjectKey, card.MeegleStoryID, card.MeegleStoryName, card.ProjectID,
		card.MeegleWorkItemID, card.MeegleURL, card.Title, card.Description, card.Reporter,
		card.ColumnStatus, card.BoundaryVerdict, card.BoundaryReason, card.TriageSummary,
		jsonStrings(card.EvidenceRefs), card.HandoffDraft, jsonStrings(card.DecisionQuestions), card.VerifyGuide,
		card.RootCauseDraft, card.SolutionDraft, card.RootCauseFinal, card.SolutionFinal, card.ExternalSyncStatus, card.ExternalSyncError, card.WorkspaceRoot,
		jsonArray[BugMatchedRepo](card.MatchedRepos), card.AssistOnly, jsonStrings(card.CurrentOperatorNames),
	}
}

func scanBugCard(row scanner) (BugCard, error) {
	var card BugCard
	err := row.Scan(&card.ID, &card.SourceType, &card.SourceChatID, &card.SourceMessageID,
		&card.MeegleProjectKey, &card.MeegleStoryID, &card.MeegleStoryName, &card.ProjectID,
		&card.MeegleWorkItemID, &card.MeegleURL, &card.Title, &card.Description, &card.Reporter,
		&card.ColumnStatus, &card.BoundaryVerdict, &card.BoundaryReason, &card.TriageSummary,
		(*jsonStrings)(&card.EvidenceRefs), &card.HandoffDraft, (*jsonStrings)(&card.DecisionQuestions), &card.VerifyGuide,
		&card.RootCauseDraft, &card.SolutionDraft, &card.RootCauseFinal, &card.SolutionFinal, &card.ExternalSyncStatus, &card.ExternalSyncError, &card.WorkspaceRoot,
		(*jsonArray[BugMatchedRepo])(&card.MatchedRepos), &card.AssistOnly, (*jsonStrings)(&card.CurrentOperatorNames), &card.CreatedAt, &card.UpdatedAt, &card.ResolutionReasonFinal)
	card.normalizeArrays()
	card.CreatedAt = card.CreatedAt.UTC()
	card.UpdatedAt = card.UpdatedAt.UTC()
	return card, err
}

// RecordBugTriage guards the workflow against concurrent syncs in other processes.
// An explicit column can reopen a resolved personal card, but cannot claim an assist card.
func (s *Store) RecordBugTriage(ctx context.Context, card BugCard, explicit bool, rootCauseDraft, solutionDraft *string) (BugCard, error) {
	card.normalizeArrays()
	return scanBugCard(s.db.QueryRowContext(ctx, `UPDATE bug_cards SET
 boundary_verdict=?, triage_summary=?, boundary_reason=?, evidence_refs=?, decision_questions=?, matched_repos=?, handoff_draft=?,
 root_cause_draft=COALESCE(?,root_cause_draft), solution_draft=COALESCE(?,solution_draft),
 root_cause_final=CASE WHEN NOT assist_only AND column_status='resolved' AND :explicit THEN '' ELSE root_cause_final END,
 solution_final=CASE WHEN NOT assist_only AND column_status='resolved' AND :explicit THEN '' ELSE solution_final END,
 resolution_reason_final=CASE WHEN NOT assist_only AND column_status='resolved' AND :explicit THEN '' ELSE resolution_reason_final END,
 external_sync_error=CASE WHEN NOT assist_only AND column_status='resolved' AND :explicit THEN '' ELSE external_sync_error END,
 external_sync_status=CASE WHEN NOT assist_only AND column_status='resolved' AND :explicit THEN 'not_synced' ELSE external_sync_status END,
 column_status=CASE WHEN assist_only OR (column_status='resolved' AND NOT :explicit) THEN column_status ELSE ? END,
 updated_at=? WHERE id=? AND external_sync_status<>'syncing' RETURNING `+cardColumns,
		card.BoundaryVerdict, card.TriageSummary, card.BoundaryReason, jsonStrings(card.EvidenceRefs), jsonStrings(card.DecisionQuestions),
		jsonArray[BugMatchedRepo](card.MatchedRepos), card.HandoffDraft, rootCauseDraft, solutionDraft, sql.Named("explicit", explicit), card.ColumnStatus, time.Now().UTC(), card.ID))
}
