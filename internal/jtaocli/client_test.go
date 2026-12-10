package jtaocli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type runFunc func(context.Context, string, ...string) ([]byte, []byte, error)

func (f runFunc) Run(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
	return f(ctx, binary, args...)
}

func TestWorkItemCLIContracts(t *testing.T) {
	workspace := "/some/project with spaces"
	req := CreateRequest{Workspace: workspace, ID: "fix-123", Title: "Fix checkout", Objective: "Preserve selection\nRun checks"}
	wantArgs := map[string][]string{
		"work create": {"--id", req.ID, "--title", req.Title, "--objective", req.Objective, "--blueprint", "bugfix", "--origin-client", "jtao-bridge", "--active=false", "--export-md=false"},
		"solo run":    {"--work-item", req.ID, "--worktree"},
		"work status": {"--id", req.ID},
	}
	responses := map[string]string{
		"work create": `{"id":"fix-123","title":"Fix checkout","status":"active","nodes":[]}`,
		"solo run":    `{"run":{"id":"run:solo:example","workItemId":"fix-123","status":"done","worktree":{"integratedBranch":"main","integratedCommit":"abc0123"}},"finalNote":"Verified"}`,
		"work status": `{"workItem":{"id":"fix-123","title":"Fix checkout","status":"done","nodes":[{"status":"done","handoff":{"summary":"Fixed checkbox state","nextSteps":["Reopen the form"]}}]},"doneGate":{"ok":true}}`,
	}
	client := New("test-jtao", runFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		command := strings.Join(args[:2], " ")
		want, ok := wantArgs[command]
		if !ok || binary != "test-jtao" || !slices.Equal(args[2:], append(want, "--workspace", workspace, "--json")) {
			t.Fatalf("command %s %v", binary, args)
		}
		return []byte(responses[command]), []byte("a diagnostic on stderr"), nil
	}))
	if item, err := client.Create(t.Context(), req); err != nil || item.Status != "active" || item.ID != req.ID {
		t.Fatalf("create = %+v, %v", item, err)
	}
	if result, err := client.RunSolo(t.Context(), workspace, req.ID); err != nil || result.Run.Status != WorkDone ||
		result.Run.Worktree.IntegratedCommit != "abc0123" {
		t.Fatalf("run = %+v, %v", result, err)
	}
	if status, err := client.Status(t.Context(), workspace, req.ID); err != nil || !status.Verified() ||
		status.WorkItem.Nodes[0].Handoff.NextSteps[0] != "Reopen the form" {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

func TestStatusRejectsFailedProcessMalformedJSONAndWrongWorkItem(t *testing.T) {
	failure := errors.New("exit status 1")
	for _, tc := range []struct {
		stdout string
		err    error
		want   string
	}{
		{"", failure, "permission denied"},
		{"unstructured progress", nil, "decode jtao work status"},
		{`{"workItem":{"id":"another","status":"done"},"doneGate":{"ok":true}}`, nil, "no matching work item"},
		{`{"workItem":{"id":"fix-123"},"doneGate":{"ok":true}}`, nil, "no matching work item"},
	} {
		client := New("", runFunc(func(context.Context, string, ...string) ([]byte, []byte, error) {
			return []byte(tc.stdout), []byte("permission denied"), tc.err
		}))
		if status, err := client.Status(t.Context(), "/workspace", "fix-123"); err == nil || !strings.Contains(err.Error(), tc.want) || (tc.err != nil && !errors.Is(err, tc.err)) || status.Verified() {
			t.Errorf("status = %+v, %v, want error containing %q", status, err, tc.want)
		}
	}
}
