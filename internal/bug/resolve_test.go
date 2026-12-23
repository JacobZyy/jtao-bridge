package bug

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type commandFunc func(context.Context, string, ...string) ([]byte, []byte, error)

func (f commandFunc) Run(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
	return f(ctx, bin, args...)
}

type replyFunc func(context.Context, *gateway.HumanApprovalToken, string, string) error

func (f replyFunc) Reply(ctx context.Context, token *gateway.HumanApprovalToken, id, text string) error {
	if err := token.AuthorizeFeishuReply(id); err != nil {
		return err
	}
	return f(ctx, token, id, text)
}

func TestResolveBugBackfillsAndTransitionsWithOptionalReply(t *testing.T) {
	type cliField struct {
		Key   string `json:"field_key"`
		Value string `json:"field_value"`
	}
	const reason = "Verified on the checkout page."
	choice := meegle.FieldUpdate{FieldKey: "category", FieldValue: "leaf-1"}
	for _, tc := range []struct {
		name         string
		transitionID string
		reply        bool
		fields       []meegle.FieldUpdate
		wantFields   []cliField
		wantCalls    []string
	}{
		{
			name: "semantic fields", transitionID: "42",
			wantFields: []cliField{{"field_3329ac", "cause"}, {"field_9d1ca1", reason}},
			wantCalls:  []string{"workitem update", "workflow transition-state", "comment add"},
		},
		{
			name: "node confirmation and reply", transitionID: "node:verified", reply: true,
			fields:     []meegle.FieldUpdate{choice},
			wantFields: []cliField{{"field_3329ac", "cause"}, {"field_9d1ca1", reason}, {"category", "leaf-1"}},
			wantCalls:  []string{"workitem update", "workflow transition", "comment add", "reply"},
		},
		{
			name:       "discovered transition",
			fields:     []meegle.FieldUpdate{choice},
			wantFields: []cliField{{"field_3329ac", "cause"}, {"field_9d1ca1", reason}, {"category", "leaf-1"}},
			wantCalls:  []string{"workflow list-state-transitions", "workitem update", "workflow transition-state", "comment add"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, cfg := engineFixture(t, nil, nil)
			card := addCard(t, engine, cfg, store.ColumnPendingVerify)
			card.MeegleWorkItemID = "98765"
			card.SolutionDraft = "A draft awaiting review."
			if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
				t.Fatal(err)
			}
			req := ResolveRequest{BugID: card.ID, TransitionID: tc.transitionID, RootCause: "cause", Solution: reason, Fields: tc.fields, ReplyInChat: tc.reply}
			var calls []string
			client := meegle.New("meegle-test", commandFunc(func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
				if data := resolutionMetadata(args[1], len(tc.fields) > 0); data != nil {
					return data, nil, nil
				}
				if bin != "meegle-test" || !slices.Equal(args[2:6], []string{"--format", "json", "--envelope", "--params"}) {
					t.Fatalf("unexpected Meegle command: %s %v", bin, args)
				}
				operation := strings.Join(args[:2], " ")
				calls = append(calls, operation)
				var params struct {
					meegle.WorkItemRef
					Fields       []cliField `json:"fields"`
					TransitionID string     `json:"transition_id"`
					NodeID       string     `json:"node_id"`
					Action       string     `json:"action"`
					WorkItemType string     `json:"work_item_type"`
					Content      string     `json:"content"`
				}
				if err := json.Unmarshal([]byte(args[6]), &params); err != nil || params.ProjectKey != "web_project" || params.WorkItemID != card.MeegleWorkItemID {
					t.Fatalf("wrong Meegle target: %+v (%v)", params, err)
				}
				switch operation {
				case "workflow list-state-transitions":
					if params.WorkItemType != "issue" {
						t.Fatalf("transition discovery type = %q", params.WorkItemType)
					}
					return []byte(`{"data":{"list":[{"transition_id":"2","to_status_name":"In progress"},{"transition_id":9007199254740993,"to_status":{"name":"已解决"}}]}}`), nil, nil
				case "workitem update":
					if !slices.Equal(params.Fields, tc.wantFields) {
						t.Fatalf("fields = %+v, want %+v", params.Fields, tc.wantFields)
					}
				case "workflow transition":
					if params.NodeID != "verified" || params.Action != "confirm" {
						t.Fatalf("node confirmation: %+v", params)
					}
				case "comment add":
					if params.Content != "已解决\n缺陷产生原因：cause\n解决方案："+req.Solution {
						t.Fatalf("wrong resolution comment: %q", params.Content)
					}
				case "workflow transition-state":
					want := tc.transitionID
					if want == "" {
						want = "9007199254740993"
					}
					if params.TransitionID != want {
						t.Fatalf("state transition = %q, want %q", params.TransitionID, want)
					}
				default:
					t.Fatalf("unexpected operation %q", operation)
				}
				saved, err := engine.db.GetBugCard(ctx, req.BugID)
				if err != nil || saved.ExternalSyncStatus != store.SyncInProgress {
					t.Fatalf("external write without persisted sync claim: %+v (%v)", saved, err)
				}
				return []byte(`{"data":{}}`), nil, nil
			}))
			chat := replyFunc(func(_ context.Context, _ *gateway.HumanApprovalToken, id, text string) error {
				calls = append(calls, "reply")
				if id != "om_bug" || text != "已解决\n缺陷产生原因：cause\n解决方案："+req.Solution {
					t.Fatalf("wrong reply: %q %q", id, text)
				}
				return nil
			})
			resolver := NewResolver(engine, client, chat)
			target, err := resolver.ResolutionTarget(t.Context(), req)
			if err != nil || target.BugID != card.ID || (target.ReplyMessageID != "") != tc.reply {
				t.Fatalf("resolution target = %+v (%v)", target, err)
			}
			httpReq := httptest.NewRequest("POST", "/api/bugs/resolve", nil).WithContext(t.Context())
			err = gateway.WithHTTPResolution(httpReq, target, func(token *gateway.HumanApprovalToken) error {
				card, err = resolver.ResolveBug(t.Context(), req, token)
				return err
			})
			if err != nil || card.ColumnStatus != store.ColumnResolved || card.ExternalSyncStatus != store.SyncSynced ||
				card.SolutionFinal != req.Solution || card.SolutionDraft != "A draft awaiting review." {
				t.Fatalf("resolved card = %+v (%v)", card, err)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("calls = %v, want %v", calls, tc.wantCalls)
			}
			if _, err := engine.MoveBug(t.Context(), MoveRequest{BugID: card.ID, TargetColumn: store.ColumnTriaging}); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("resolved card was mutable: %v", err)
			}
		})
	}
}

func TestResolveRequiresApprovalForLocalCardsAndBindsReplyChoice(t *testing.T) {
	engine, cfg := engineFixture(t, nil, nil)
	card := addCard(t, engine, cfg, store.ColumnPendingVerify)
	resolver := NewResolver(engine, nil, nil)
	req := ResolveRequest{BugID: card.ID, RootCause: "cause", Solution: "Verified"}
	if _, err := resolver.ResolveBug(t.Context(), req, nil); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
		t.Fatalf("unconfirmed resolution = %v", err)
	}
	if err := gateway.WithCLIResolution(t.Context(), true, gateway.ResolutionTarget{BugID: "another-bug"}, func(token *gateway.HumanApprovalToken) error {
		_, err := resolver.ResolveBug(t.Context(), req, token)
		return err
	}); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
		t.Fatalf("wrong approval target = %v", err)
	}
	target, err := resolver.ResolutionTarget(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.WithCLIResolution(t.Context(), true, target, func(token *gateway.HumanApprovalToken) error {
		optedIn := req
		optedIn.ReplyInChat = true
		_, err := resolver.ResolveBug(t.Context(), optedIn, token)
		return err
	}); !errors.Is(err, gateway.ErrHumanApprovalRequired) {
		t.Fatalf("unapproved reply choice = %v", err)
	}
	if got := onlyCard(t, engine); got.ColumnStatus != store.ColumnPendingVerify {
		t.Fatalf("approval denial changed the card: %+v", got)
	}
	if card, err := approvedResolve(t, resolver, req); err != nil || card.ColumnStatus != store.ColumnResolved {
		t.Fatalf("local-only approval = %+v (%v)", card, err)
	}
}

func TestResolveFromAnyOpenColumnWithLiveMeegleStates(t *testing.T) {
	for _, column := range []store.ColumnStatus{
		store.ColumnTriaging, store.ColumnFixing, store.ColumnNeedsHuman, store.ColumnOutOfScope, store.ColumnPendingVerify,
	} {
		t.Run(string(column), func(t *testing.T) {
			engine, cfg := engineFixture(t, nil, nil)
			cfg.Projects[0].MeegleBugType = "custom_issue"
			card := addCard(t, engine, cfg, column)
			card.MeegleWorkItemID = "42"
			if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
				t.Fatal(err)
			}
			if column == store.ColumnFixing {
				engine.activeRuns.Store(card.ID, struct{}{})
			}
			alreadyResolved := column == store.ColumnOutOfScope
			var calls []string
			client := meegle.New("", commandFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if data := resolutionMetadata(args[1], false); data != nil {
					return data, nil, nil
				}
				calls = append(calls, args[1])
				switch args[1] {
				case "list-state-transitions":
					if !strings.Contains(args[6], `"work_item_type":"custom_issue"`) {
						t.Fatalf("wrong workflow type: %s", args[6])
					}
					if alreadyResolved {
						return []byte(`{"data":{"state_key":"RESOLVED","transition":[]}}`), nil, nil
					}
					return []byte(`{"data":{"state_key":"OPEN","transition":[{"id":"close","state_key":"CLOSED"},{"id":99,"state_key":"RESOLVED","state_name":"已解决"}]}}`), nil, nil
				case "transition-state":
					if !strings.Contains(args[6], `"transition_id":"99"`) {
						t.Fatalf("unexpected transition: %s", args[6])
					}
				case "update":
				case "add":
					if !strings.Contains(args[6], `"content":"已解决\n缺陷产生原因：cause\n解决方案：验证通过"`) {
						t.Fatalf("unexpected comment: %s", args[6])
					}
				default:
					t.Fatalf("unexpected write: %v", args)
				}
				return []byte(`{"data":null}`), nil, nil
			}))
			got, err := approvedResolve(t, NewResolver(engine, client, nil), ResolveRequest{BugID: card.ID, RootCause: "cause", Solution: " 验证通过 "})
			want := []string{"list-state-transitions", "update", "transition-state", "add"}
			if alreadyResolved {
				want = []string{"list-state-transitions", "update", "add"}
			}
			if err != nil || got.ColumnStatus != store.ColumnResolved || got.ExternalSyncStatus != store.SyncSynced || !slices.Equal(calls, want) {
				t.Fatalf("resolved = %+v (%v), calls = %v", got, err, calls)
			}
		})
	}
}

func TestResolveMissingTransitionLeavesBugOpen(t *testing.T) {
	engine, cfg := engineFixture(t, nil, nil)
	card := addCard(t, engine, cfg, store.ColumnTriaging)
	card.MeegleWorkItemID = "42"
	if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	client := meegle.New("", commandFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if data := resolutionMetadata(args[1], false); data != nil {
			return data, nil, nil
		}
		if args[1] != "list-state-transitions" {
			t.Fatalf("unexpected write: %v", args)
		}
		return []byte(`{"data":{"state_key":"OPEN","transition":[{"id":1,"state_key":"CLOSED","state_name":"已关闭"}]}}`), nil, nil
	}))
	_, err := approvedResolve(t, NewResolver(engine, client, nil), ResolveRequest{BugID: card.ID, RootCause: "cause", Solution: "Verified"})
	if !errors.Is(err, ErrInvalidResolution) || !strings.Contains(err.Error(), "RESOLVED") || onlyCard(t, engine).ColumnStatus != store.ColumnTriaging {
		t.Fatalf("missing RESOLVED transition = %v", err)
	}
}

func TestResolveCommentFailureIsAuditedAndStillReplies(t *testing.T) {
	engine, cfg := engineFixture(t, nil, nil)
	card := addCard(t, engine, cfg, store.ColumnNeedsHuman)
	card.MeegleWorkItemID = "42"
	if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	var calls []string
	client := meegle.New("", commandFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if data := resolutionMetadata(args[1], false); data != nil {
			return data, nil, nil
		}
		calls = append(calls, args[1])
		if args[0] == "comment" {
			return nil, nil, errors.New("comment refused")
		}
		return []byte(`{"data":{}}`), nil, nil
	}))
	chat := replyFunc(func(context.Context, *gateway.HumanApprovalToken, string, string) error {
		calls = append(calls, "reply")
		return nil
	})
	got, err := approvedResolve(t, NewResolver(engine, client, chat), ResolveRequest{
		BugID: card.ID, TransitionID: "resolve", RootCause: "cause", Solution: "Verified", ReplyInChat: true,
	})
	if err != nil || got.ColumnStatus != store.ColumnResolved || !strings.Contains(got.ExternalSyncError, "comment refused") ||
		!slices.Equal(calls, []string{"update", "transition-state", "add", "reply"}) {
		t.Fatalf("comment failure = %+v (%v), calls = %v", got, err, calls)
	}
	log, err := engine.db.LatestAuditLog(t.Context(), "comment_meegle_resolved")
	if err != nil || log.BugID != card.ID || !strings.Contains(log.Details, "comment refused") {
		t.Fatalf("comment audit = %+v, %v", log, err)
	}
}

func TestResolveAmbiguousTransitionLeavesBugOpen(t *testing.T) {
	engine, cfg := engineFixture(t, nil, nil)
	card := addCard(t, engine, cfg, store.ColumnPendingVerify)
	card.MeegleWorkItemID = "5"
	if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	client := meegle.New("", commandFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if data := resolutionMetadata(args[1], false); data != nil {
			return data, nil, nil
		}
		if args[1] != "list-state-transitions" {
			t.Fatalf("unexpected write: %v", args)
		}
		return []byte(`{"data":{"transitions":[{"transition_id":"a","to_status_name":"Resolved"},{"transition_id":"b","to_status_name":"已解决"}]}}`), nil, nil
	}))
	_, err := approvedResolve(t, NewResolver(engine, client, nil), ResolveRequest{BugID: card.ID, RootCause: "cause", Solution: "Verified"})
	if !errors.Is(err, ErrInvalidResolution) {
		t.Fatalf("ambiguous transition = %v", err)
	}
	got := onlyCard(t, engine)
	if got.ColumnStatus != store.ColumnPendingVerify || got.ExternalSyncStatus != store.SyncNotSynced {
		t.Fatalf("ambiguous transition modified card: %+v", got)
	}
}

func TestResolveRecordsExternalFailureAndRequiresFreshApprovalToRetry(t *testing.T) {
	for _, failed := range []string{"update", "transition-state", "reply"} {
		t.Run(failed, func(t *testing.T) {
			engine, cfg := engineFixture(t, nil, nil)
			card := addCard(t, engine, cfg, store.ColumnPendingVerify)
			card.MeegleWorkItemID = "5"
			if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("transport failed")
			retry := false
			var calls []string
			client := meegle.New("", commandFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if data := resolutionMetadata(args[1], false); data != nil {
					return data, nil, nil
				}
				calls = append(calls, args[1])
				if !retry && args[1] == failed {
					return nil, nil, failure
				}
				if args[1] == "list-state-transitions" {
					return []byte(`{"data":{"state_key":"RESOLVED"}}`), nil, nil
				}
				return []byte(`{"data":{}}`), nil, nil
			}))
			resolver := NewResolver(engine, client, replyFunc(func(context.Context, *gateway.HumanApprovalToken, string, string) error {
				calls = append(calls, "reply")
				if !retry {
					return failure
				}
				return nil
			}))
			req := ResolveRequest{BugID: card.ID, TransitionID: "42", RootCause: "cause", Solution: "Verified", ReplyInChat: true}
			got, err := approvedResolve(t, resolver, req)
			want := []string{"update", "transition-state", "add", "reply"}
			if !slices.Equal(calls, want[:slices.Index(want, failed)+1]) || !errors.Is(err, failure) ||
				got.ColumnStatus != store.ColumnResolved || got.ExternalSyncStatus != store.SyncFailed ||
				!strings.Contains(got.ExternalSyncError, "transport failed") || got.RootCauseFinal != req.RootCause || got.SolutionFinal != req.Solution {
				t.Fatalf("after %s failure: %+v (%v), calls %v", failed, got, err, calls)
			}
			before := len(calls)
			for _, invalid := range []ResolveRequest{{BugID: card.ID, TransitionID: "42", RootCause: " ", Solution: "fix"}, {BugID: card.ID, TransitionID: "node:verify", RootCause: "cause", Solution: " "}} {
				if _, err := resolver.ResolveBug(t.Context(), invalid, nil); !errors.Is(err, ErrInvalidResolution) || len(calls) != before {
					t.Fatalf("invalid retry: %v %v", err, calls)
				}
				saved := onlyCard(t, engine)
				if saved.RootCauseFinal != req.RootCause || saved.SolutionFinal != req.Solution || saved.ExternalSyncStatus != store.SyncFailed {
					t.Fatalf("lost confirmed values %+v", saved)
				}
			}
			if _, err := resolver.ResolveBug(t.Context(), req, nil); !errors.Is(err, gateway.ErrHumanApprovalRequired) || len(calls) != before {
				t.Fatalf("unapproved retry = %v, calls %v", err, calls)
			}
			if _, err := engine.MoveBug(t.Context(), MoveRequest{BugID: card.ID, TargetColumn: store.ColumnTriaging}); !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("failed sync unlocked a normal move: %v", err)
			}
			retry = true
			calls = nil
			req.Solution = "Verified again"
			if failed == "reply" {
				// The first attempt reached the target state before the reply failed.
				req.TransitionID = ""
				want = []string{"list-state-transitions", "update", "add", "reply"}
			}
			got, err = approvedResolve(t, resolver, req)
			if err != nil || got.ColumnStatus != store.ColumnResolved || got.ExternalSyncStatus != store.SyncSynced ||
				got.ExternalSyncError != "" || got.SolutionFinal != req.Solution || !slices.Equal(calls, want) {
				t.Fatalf("retry = %+v (%v), calls %v", got, err, calls)
			}
			if _, err := approvedResolve(t, resolver, req); !errors.Is(err, ErrInvalidTransition) || !slices.Equal(calls, want) {
				t.Fatalf("repeated successful resolution = %v, calls %v", err, calls)
			}
		})
	}
}

func TestResolveInvalidatesCacheOnlyForRequiredStateFields(t *testing.T) {
	for _, tc := range []struct {
		name, transitionID, failure string
		invalidate                  bool
	}{
		{"missing state field", "42", "ErrFieldRequired", true},
		{"unrelated error", "42", "offline", false},
		{"node field", "node:verify", "ErrFieldRequired", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, cfg := engineFixture(t, nil, nil)
			card := addCard(t, engine, cfg, store.ColumnPendingVerify)
			card.MeegleWorkItemID = "5"
			if err := engine.db.UpdateBugCard(ctx, card); err != nil {
				t.Fatal(err)
			}
			if err := engine.db.UpsertResolveFieldsCache(ctx, card.MeegleProjectKey, ResolvedStateKey, []byte("[]")); err != nil {
				t.Fatal(err)
			}
			metadataCalls := 0
			client := meegle.New("", commandFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if args[1] == "meta-fields" {
					metadataCalls++
				}
				if data := resolutionMetadata(args[1], false); data != nil {
					return data, nil, nil
				}
				if args[1] == "update" {
					return []byte(`{"data":{}}`), nil, nil
				}
				if args[1] != "transition-state" && args[1] != "transition" {
					t.Fatalf("unexpected Meegle command %v", args)
				}
				return []byte(`{"error":{"code":"` + tc.failure + `"}}`), nil, nil
			}))
			got, err := approvedResolve(t, NewResolver(engine, client, nil), ResolveRequest{
				BugID: card.ID, TransitionID: tc.transitionID, RootCause: "cause", Solution: "Verified",
			})
			if !errors.Is(err, ErrResolutionSyncFailed) || got.ExternalSyncStatus != store.SyncFailed || !strings.Contains(got.ExternalSyncError, tc.failure) {
				t.Fatalf("failed transition = %+v, err = %v", got, err)
			}
			before := metadataCalls
			if _, err := client.ProjectResolveTextFields(ctx, card.MeegleProjectKey); err != nil {
				t.Fatal(err)
			}
			if before == 0 || (metadataCalls > before) != tc.invalidate {
				t.Fatalf("metadata calls before = %d, after = %d, want invalidation = %t", before, metadataCalls, tc.invalidate)
			}
			data, err := engine.db.GetResolveFieldsCache(ctx, card.MeegleProjectKey, ResolvedStateKey)
			if tc.invalidate {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("stale schema = %s, err = %v", data, err)
				}
			} else if err != nil || string(data) != "[]" {
				t.Fatalf("expected original schema, got %s, err = %v", data, err)
			}
		})
	}
}

func approvedResolve(t *testing.T, resolver *Resolver, req ResolveRequest) (store.BugCard, error) {
	t.Helper()
	target, err := resolver.ResolutionTarget(t.Context(), req)
	if err != nil {
		return store.BugCard{}, err
	}
	var card store.BugCard
	err = gateway.WithCLIResolution(t.Context(), true, target, func(token *gateway.HumanApprovalToken) error {
		var resolveErr error
		card, resolveErr = resolver.ResolveBug(t.Context(), req, token)
		return resolveErr
	})
	return card, err
}

func resolutionMetadata(op string, category bool) []byte {
	switch op {
	case "list-state-required":
		if category {
			return []byte(`{"data":{"form_items":[{"key":"field_9d1ca1"},{"key":"category"},{"key":"field_3329ac"}]}}`)
		}
		return []byte(`{"data":{"form_items":[]}}`)
	case "meta-fields":
		return []byte(`{"data":{"list":[{"field_key":"field_9d1ca1","field_name":"解决方案","field_type":"multi-text"},{"field_key":"category","field_name":"问题归类","field_type":"tree-select","option":[{"option_id":"leaf-1"}]},{"field_key":"field_3329ac","field_name":"缺陷产生原因","field_type":"multi-text"}]}}`)
	}
	return nil
}
