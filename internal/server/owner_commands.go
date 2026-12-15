package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/resolver"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func (b *Bridge) handleOwnerCommand(ctx context.Context, adapter gateway.ChannelAdapter, event gateway.InboundEvent) (bool, error) {
	cfg := b.currentConfig()
	ownerID := cfg.OwnerOpenID
	if ownerID == "" || event.SenderOpenID != ownerID {
		return false, nil
	}
	command, args, ok := gateway.ParseControlCommand(event)
	if !ok {
		return false, nil
	}
	return true, gateway.WithOwnerCommandReply(event.SenderOpenID, ownerID, event.MessageID, func(approval *gateway.HumanApprovalToken) error {
		message := b.ownerCommandMessage(ctx, adapter, event.ChatID, command, args)
		if event.ChatType == gateway.ChatGroup && (cfg.IsGroupChatMuted() || b.currentConfig().IsGroupChatMuted()) {
			_, err := b.db.CreateAuditLog(ctx, store.AuditLog{
				Action: "owner_command_" + command, Actor: ownerID, Details: event.ChatID + "\n" + message,
			})
			b.notify()
			return err
		}
		return adapter.Reply(ctx, approval, event.MessageID, message)
	})
}

func (b *Bridge) ownerCommandMessage(ctx context.Context, adapter gateway.ChannelAdapter, chatID, command, args string) string {
	switch command {
	case "bind":
		req := BindRequest{ChatID: chatID}
		if strings.Contains(args, "://") {
			req.StoryURL = args
		} else {
			req.StoryID = args
		}
		result, err := b.bindProject(ctx, req, adapter)
		if err != nil {
			if errors.Is(err, errStoryDiscovery) {
				return fmt.Sprintf("Bind failed. %v\nUse /bind <Meegle story URL> to select the story.", err)
			}
			return fmt.Sprintf("Bind failed. %v", err)
		}
		return result.Message
	case "unbind":
		result, err := b.UnbindProject(ctx, UnbindRequest{ChatID: chatID})
		if err != nil {
			return fmt.Sprintf("Unbind failed. %v", err)
		}
		return result.Message
	case "sync":
		var summary bug.SyncSummary
		for _, project := range b.chatProjects(chatID) {
			if !project.Enabled || project.Archived {
				continue
			}
			result := b.syncBoundProject(ctx, project.ID)
			summary.Projects++
			summary.Created += result.Created
			summary.Updated += result.Updated
			summary.Unchanged += result.Unchanged
			summary.Errors = append(summary.Errors, result.Errors...)
		}
		if summary.Projects != 0 {
			return describeSync(summary)
		}
	case "status":
		var descriptions []string
		for _, project := range b.chatProjects(chatID) {
			description := describeProject(project)
			if !project.Enabled {
				description += " · disabled"
			} else if project.Archived {
				description += " · archived"
			}
			descriptions = append(descriptions, description)
		}
		if len(descriptions) != 0 {
			return strings.Join(descriptions, "\n")
		}
	}
	return "Use /bind <Meegle story URL> to bind this chat."
}

func (b *Bridge) chatProjects(chatID string) []config.BugProjectConfig {
	var projects []config.BugProjectConfig
	for _, project := range b.currentConfig().Projects {
		if slices.Contains(project.FeishuChatIDs, chatID) {
			projects = append(projects, project)
		}
	}
	return projects
}

func describeProject(project config.BugProjectConfig) string {
	message := project.Name
	if project.MeegleStoryName != "" && project.MeegleStoryName != project.Name {
		message += " / " + project.MeegleStoryName
	}
	if project.MeegleStoryID != "" {
		message += " (#" + project.MeegleStoryID + ")"
	}
	if project.WorkspaceRoot == "" {
		return message + " · local workspace unassigned"
	}
	name := filepath.Base(project.WorkspaceRoot)
	for _, repo := range project.BoundRepos {
		if repo.WorkspaceRoot == project.WorkspaceRoot {
			name = cmp.Or(repo.Name, name)
			break
		}
	}
	return fmt.Sprintf("%s · %s (%s) · branch %s", message, name, project.WorkspaceRoot, cmp.Or(project.TargetBranch, "HEAD"))
}

func describeBranchSwitches(results []resolver.BranchSwitchResult) string {
	var lines []string
	for _, r := range results {
		if r.Branch == "" && r.Warning == "" {
			continue
		}
		var detail string
		switch r.Status {
		case resolver.BranchSwitched:
			detail = "switched to " + r.Branch
		case resolver.BranchUpdated:
			detail = "fast-forwarded " + r.Branch
		case resolver.BranchUpToDate:
			detail = r.Branch + " is up to date"
		case resolver.BranchAhead:
			detail = r.Branch + " is ahead of origin"
		case resolver.BranchSkipped:
			detail = "skipped " + r.Branch
		}
		line := r.Name + " · " + detail
		if r.Warning != "" {
			line = "Warning · " + line + " (" + r.Warning + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func describeSync(summary bug.SyncSummary) string {
	message := fmt.Sprintf("Sync processed %d bugs (%d created, %d updated, %d unchanged).",
		summary.Created+summary.Updated+summary.Unchanged, summary.Created, summary.Updated, summary.Unchanged)
	if len(summary.Errors) != 0 {
		message += fmt.Sprintf(" Sync errors for %d projects. %s", len(summary.Errors), summary.Errors[0].Error)
	}
	return message
}
