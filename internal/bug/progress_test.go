package bug

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/jtaocli"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func TestMoveToFixingSyncsProgressOnlyOnce(t *testing.T) {
	const available = `{"data":{"state_key":"OPEN","transition":[{"id":1,"state_key":"RESOLVED"},{"id":42,"state_name":"处理中"}]}}`
	for _, tc := range []struct {
		name, states, fail, warning string
		calls                       []string
	}{
		{"start", available, "", "", []string{"list-state-transitions", "transition-state", "add"}},
		{"already started", `{"data":{"state_key":"in_progress","transition":[{"id":42,"state_key":"IN PROGRESS"}]}}`, "", "", []string{"list-state-transitions"}},
		{"no transition", `{"data":{"state_key":"OPEN","transition":[{"id":1,"state_key":"RESOLVED"}]}}`, "", "IN PROGRESS", []string{"list-state-transitions"}},
		{"discovery failed", available, "list-state-transitions", "refused", []string{"list-state-transitions"}},
		{"required fields", available, "transition-state", "refused", []string{"list-state-transitions", "transition-state"}},
		{"comment failed", available, "add", "refused", []string{"list-state-transitions", "transition-state", "add"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, cfg := engineFixture(t, false, nil, nil)
			card := addCard(t, engine, cfg, store.ColumnNeedsHuman)
			card.MeegleWorkItemID = "123"
			if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
				t.Fatal(err)
			}
			var calls []string
			engine.Meegle = meegle.New("", commandFunc(func(ctx context.Context, _ string, args ...string) ([]byte, []byte, error) {
				calls = append(calls, args[1])
				var params struct {
					meegle.WorkItemRef
					TransitionID string `json:"transition_id"`
					Content      string `json:"content"`
				}
				if err := json.Unmarshal([]byte(args[6]), &params); err != nil || params.WorkItemID != "123" || params.ProjectKey != card.MeegleProjectKey {
					t.Fatalf("unexpected target: %+v (%v)", params, err)
				}
				if stored, err := engine.db.GetBugCard(ctx, card.ID); err != nil || stored.ColumnStatus != store.ColumnFixing {
					t.Fatalf("local fixing must be committed first: %+v (%v)", stored, err)
				}
				if args[1] == tc.fail {
					return nil, nil, errors.New("refused by Meegle")
				}
				switch strings.Join(args[:2], " ") {
				case "workflow list-state-transitions":
					return []byte(tc.states), nil, nil
				case "workflow transition-state":
					if params.TransitionID != "42" {
						t.Fatalf("unexpected transition: %+v", params)
					}
				case "comment add":
					if params.Content != "已接手处理中" {
						t.Fatalf("unexpected comment: %+v", params)
					}
				default:
					t.Fatalf("unapproved operation: %v", args)
				}
				return []byte(`{"data":null}`), nil, nil
			}))
			for range 2 {
				got, err := engine.MoveBug(t.Context(), MoveRequest{BugID: card.ID, TargetColumn: store.ColumnFixing})
				if err != nil || got.ColumnStatus != store.ColumnFixing || !strings.Contains(got.ExternalSyncError, tc.warning) ||
					(tc.warning == "" && got.ExternalSyncError != "") {
					t.Fatalf("move to fixing = %+v, %v", got, err)
				}
			}
			logs, err := engine.db.ListAuditLogs(t.Context())
			if err != nil || len(logs) != 1 || logs[0].Action != "transition_meegle_in_progress" ||
				logs[0].BugID != card.ID || !strings.Contains(logs[0].Details, tc.warning) || !slices.Equal(calls, tc.calls) {
				t.Fatalf("audit = %+v, %v, commands = %v", logs, err, calls)
			}
		})
	}
}

func TestDispatchStartsSoloEvenWhenMeegleRefusesTransition(t *testing.T) {
	for _, fail := range []bool{false, true} {
		started := make(chan struct{})
		engine, cfg := engineFixture(t, false, nil, workStub{
			create: func(_ context.Context, req jtaocli.CreateRequest) (jtaocli.WorkItem, error) {
				return jtaocli.WorkItem{ID: req.ID, Title: req.Title}, nil
			},
			run: func(context.Context, string, string, jtaocli.SoloOptions) (jtaocli.SoloResult, error) {
				close(started)
				var result jtaocli.SoloResult
				result.Run.Status = jtaocli.WorkDone
				return result, nil
			},
		})
		card := addCard(t, engine, cfg, store.ColumnTriaging)
		card.MeegleWorkItemID = "42"
		if err := engine.db.UpdateBugCard(t.Context(), card); err != nil {
			t.Fatal(err)
		}
		var commented bool
		engine.Meegle = meegle.New("", commandFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			switch args[1] {
			case "list-state-transitions":
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("Meegle blocked the Solo launch")
				}
				return []byte(`{"data":{"state_key":"OPEN","transition":[{"id":"start","state_key":"IN_PROGRESS"}]}}`), nil, nil
			case "transition-state":
				if !strings.Contains(args[6], `"transition_id":"start"`) {
					t.Fatalf("wrong transition: %v", args)
				}
				if fail {
					return nil, nil, errors.New("missing required fields")
				}
			case "add":
				commented = strings.Contains(args[6], "已接手处理中")
			default:
				t.Fatalf("unexpected Meegle command: %v", args)
			}
			return []byte(`{"data":null}`), nil, nil
		}))
		got, err := engine.DispatchFix(t.Context(), DispatchRequest{BugID: card.ID})
		engine.WaitForRuns()
		if err != nil || got.ColumnStatus != store.ColumnFixing || commented == fail ||
			strings.Contains(got.ExternalSyncError, "missing required fields") != fail {
			t.Fatalf("dispatch (fail=%t) = %+v, %v, commented=%t", fail, got, err, commented)
		}
	}
}
