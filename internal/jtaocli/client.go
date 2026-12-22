package jtaocli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/channel"
	"github.com/JacobZyy/jtao-bridge/internal/config"
)

const (
	WorkDone         = "done"
	WorkMergePending = "merge_pending"
	WorkBlocked      = "blocked"
	WorkCancelled    = "cancelled"
)

type CreateRequest struct {
	Workspace string
	ID        string
	Title     string
	Objective string
}

type WorkItem struct {
	ID               string     `json:"id"`
	Title            string     `json:"title"`
	Objective        string     `json:"objective"`
	Status           string     `json:"status"`
	Nodes            []TaskNode `json:"nodes"`
	IntegrationError string     `json:"integrationError,omitempty"`
	ConflictFiles    []string   `json:"conflictFiles,omitempty"`
	DirtyFiles       []string   `json:"dirtyFiles,omitempty"`
}

type TaskNode struct {
	Status  string   `json:"status"`
	Handoff *Handoff `json:"handoff"`
}

type Handoff struct {
	Summary   string   `json:"summary"`
	NextSteps []string `json:"nextSteps"`
}

type WorkStatus struct {
	WorkItem WorkItem  `json:"workItem"`
	DoneGate *DoneGate `json:"doneGate"`
}

type DoneGate struct {
	OK bool `json:"ok"`
}

func (s WorkStatus) Verified() bool {
	return s.WorkItem.Status == WorkDone && s.DoneGate != nil && s.DoneGate.OK
}

type SoloResult struct {
	Run struct {
		WorkItemID string `json:"workItemId"`
		Status     string `json:"status"`
		Worktree   struct {
			IntegratedBranch string `json:"integratedBranch"`
			IntegratedCommit string `json:"integratedCommit"`
		} `json:"worktree"`
	} `json:"run"`
	FinalNote string `json:"finalNote"`
}

type SoloOptions struct {
	BaseRef      string
	DeliveryMode config.DeliveryMode
}

type Client struct {
	binary string
	runner channel.Runner
}

func New(binary string, runner channel.Runner) *Client {
	if binary == "" {
		binary = "jtao"
	}
	if runner == nil {
		runner = channel.ExecRunner{}
	}
	return &Client{binary: binary, runner: runner}
}

func (c *Client) Create(ctx context.Context, req CreateRequest) (WorkItem, error) {
	var item WorkItem
	if req.ID == "" || strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Objective) == "" {
		return item, errors.New("jtao work create requires an ID, title, and objective")
	}
	err := c.call(ctx, req.Workspace, &item, "work", "create",
		"--id", req.ID, "--title", req.Title, "--objective", req.Objective, "--blueprint", "bugfix",
		"--origin-client", "jtao-bridge", "--active=false", "--export-md=false")
	if err == nil {
		err = checkWorkItem(item, req.ID)
	}
	return item, err
}

// RunSolo waits for the foreground jtao process. The engine owns its background lifecycle.
func (c *Client) RunSolo(ctx context.Context, workspace, id string, opts SoloOptions) (SoloResult, error) {
	var result SoloResult
	if id == "" {
		return result, errors.New("jtao solo run requires a work item ID")
	}
	args := []string{"solo", "run", "--work-item", id, "--isolation-mode", "worktree"}
	if opts.BaseRef != "" {
		args = append(args, "--base-ref", opts.BaseRef)
	}
	if opts.DeliveryMode != "" {
		args = append(args, "--delivery-mode", string(opts.DeliveryMode))
	}
	err := c.call(ctx, workspace, &result, args...)
	if err == nil && (result.Run.WorkItemID != id || result.Run.Status == "") {
		err = errors.New("jtao solo run returned no matching run status")
	}
	return result, err
}

func (c *Client) Status(ctx context.Context, workspace, id string) (WorkStatus, error) {
	var status WorkStatus
	if id == "" {
		return status, errors.New("jtao work status requires a work item ID")
	}
	if err := c.call(ctx, workspace, &status, "work", "status", "--id", id); err != nil {
		return WorkStatus{}, err
	}
	if err := checkWorkItem(status.WorkItem, id); err != nil {
		return WorkStatus{}, err
	}
	return status, nil
}

func checkWorkItem(item WorkItem, id string) error {
	if item.ID != id || item.Status == "" {
		return fmt.Errorf("jtao returned no matching work item status for %q", id)
	}
	return nil
}

func (c *Client) call(ctx context.Context, workspace string, target any, args ...string) error {
	if strings.TrimSpace(workspace) == "" {
		return errors.New("jtao workspace is required")
	}
	command := strings.Join(args[:2], " ")
	stdout, stderr, err := c.runner.Run(ctx, c.binary, append(args, "--workspace", workspace, "--json")...)
	if err != nil {
		if detail := strings.TrimSpace(string(stderr)); detail != "" {
			return fmt.Errorf("jtao %s: %w: %s", command, err, detail)
		}
		return fmt.Errorf("jtao %s: %w", command, err)
	}
	if err := json.Unmarshal(stdout, target); err != nil {
		return fmt.Errorf("decode jtao %s result: %w", command, err)
	}
	return nil
}
