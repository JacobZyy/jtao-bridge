package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/resolver"
)

var (
	errInvalidBinding  = errors.New("invalid project binding request")
	errBindingNotFound = errors.New("project binding target not found")
	errStoryDiscovery  = errors.New("Meegle story discovery failed")
)

type BindRequest struct {
	ChatID        string `json:"chatId,omitempty"`
	ChatName      string `json:"chatName,omitempty"`
	StoryURL      string `json:"storyUrl,omitempty"`
	ProjectKey    string `json:"projectKey,omitempty"`
	StoryID       string `json:"storyId,omitempty"`
	WorkspaceRoot string `json:"workspaceRoot,omitempty"`
	SyncAfterBind *bool  `json:"syncAfterBind,omitempty"`
}

type BindResult struct {
	Project        config.BugProjectConfig       `json:"project"`
	BranchSwitches []resolver.BranchSwitchResult `json:"branchSwitches,omitempty"`
	SyncSummary    *bug.SyncSummary              `json:"syncSummary,omitempty"`
	Message        string                        `json:"message"`
}

type UnbindRequest struct {
	ChatID    string `json:"chatId,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
}

type UnbindResult struct {
	ArchivedProjectIDs []string `json:"archivedProjectIds,omitempty"`
	RemovedChatIDs     []string `json:"removedChatIds"`
	ProjectID          string   `json:"projectId,omitempty"`
	Message            string   `json:"message"`
}

func (b *Bridge) BindProject(ctx context.Context, req BindRequest) (BindResult, error) {
	return b.bindProject(ctx, req, nil)
}

func (b *Bridge) bindProject(ctx context.Context, req BindRequest, adapter gateway.ChannelAdapter) (BindResult, error) {
	if req.StoryURL == "" && req.StoryID == "" && req.ChatID == "" {
		return BindResult{}, fmt.Errorf("%w: provide storyUrl, storyId, or chatId", errInvalidBinding)
	}
	if req.WorkspaceRoot != "" && !filepath.IsAbs(req.WorkspaceRoot) {
		return BindResult{}, fmt.Errorf("%w: workspaceRoot must be an absolute path", errInvalidBinding)
	}
	if strings.TrimSpace(req.ChatID) != req.ChatID {
		return BindResult{}, fmt.Errorf("%w: chatId must be an ID without surrounding whitespace", errInvalidBinding)
	}
	cfg := b.currentConfig()
	chatName := req.ChatName
	var chatErr error
	if req.ChatID != "" && chatName == "" {
		chatName, chatErr = b.lookupChatName(ctx, cfg.ChannelMode, adapter, req.ChatID)
	}
	story, err := b.resolveStory(ctx, cfg, req, chatName)
	if err != nil {
		if req.StoryURL == "" && req.StoryID == "" {
			err = errors.Join(fmt.Errorf("%w: %w", errStoryDiscovery, err), chatErr)
		}
		return BindResult{}, err
	}
	if strings.TrimSpace(story.Name) == "" {
		return BindResult{}, fmt.Errorf("%w: Meegle story %q has no name for scoped bug sync", errBindingNotFound, story.WorkItemID)
	}
	chatID := cmp.Or(req.ChatID, story.GroupID)
	if req.ChatID == "" && chatID != "" && chatName == "" {
		chatName, _ = b.lookupChatName(ctx, cfg.ChannelMode, adapter, chatID)
	}
	repos, err := resolveRepos(ctx, cfg, story, chatID, chatName, req.WorkspaceRoot)
	if err != nil {
		return BindResult{}, err
	}
	project, err := b.saveBinding(ctx, story, bindingOptions{chatID: chatID, workspaceRoot: req.WorkspaceRoot, repos: repos})
	if err != nil {
		return BindResult{}, err
	}
	// Only manual binds change checkouts. Run Git outside configMu, before sync reads the workspaces.
	result := BindResult{
		Project:        wireProject(project),
		BranchSwitches: resolver.SwitchRepoBranches(ctx, project),
		Message:        "Bound " + describeProject(project),
	}
	if branches := describeBranchSwitches(result.BranchSwitches); branches != "" {
		result.Message += "\n" + branches
	}
	if req.SyncAfterBind == nil || *req.SyncAfterBind {
		summary := b.syncBoundProject(ctx, project.ID)
		result.SyncSummary = &summary
		result.Message += "\n" + describeSync(summary)
	}
	return result, nil
}

func resolveRepos(ctx context.Context, cfg config.Config, story meegle.StoryInfo, chatID, chatName, hint string) ([]config.BoundRepo, error) {
	if len(cfg.RepoResolverCommand) == 0 {
		return nil, nil
	}
	resolved, err := resolver.Invoke(ctx, cfg.RepoResolverCommand, resolver.ResolveInput{
		ChatID: chatID, ChatName: chatName, MeegleProjectKey: story.ProjectKey, MeegleSimpleName: story.SimpleName,
		MeegleStoryID: story.WorkItemID, MeegleStoryName: story.Name, MeegleStoryURL: story.URL, Hint: hint,
	})
	if err != nil {
		return nil, err
	}
	roots := cfg.WorkspaceRoots
	if hint != "" {
		roots = append([]string{hint}, roots...)
	}
	return resolver.MatchLocalWorkspaces(resolved.Repos, roots, ""), nil
}

func (b *Bridge) autoBindStory(ctx context.Context, project config.BugProjectConfig, item meegle.Bug) (config.BugProjectConfig, error) {
	cfg := b.currentConfig()
	for _, existing := range cfg.Projects {
		if existing.MeegleProjectKey != project.MeegleProjectKey || existing.MeegleStoryID != item.LinkedStoryID {
			continue
		}
		if !existing.Enabled || existing.Archived {
			return config.BugProjectConfig{}, nil
		}
		if existing.WorkspaceRoot != "" {
			return existing, nil
		}
		project = existing
		break
	}
	if len(cfg.RepoResolverCommand) == 0 {
		return project, nil
	}
	space := meegle.ProjectInfo{ProjectKey: project.MeegleProjectKey, Name: project.Name, SimpleName: project.MeegleSimpleName}
	story := space.Story(item.LinkedStoryID, item.LinkedStoryName)
	if project.MeegleStoryID == item.LinkedStoryID {
		story.Name = cmp.Or(story.Name, project.MeegleStoryName)
		story.URL = cmp.Or(project.MeegleStoryURL, story.URL)
	}
	if story.Name == "" {
		lookupCtx, cancel := context.WithTimeout(ctx, time.Minute)
		detail, err := b.getProjectStory(lookupCtx, space, item.LinkedStoryID)
		cancel()
		if err != nil {
			return project, err
		}
		if detail.WorkItemID != item.LinkedStoryID || detail.ProjectKey != space.ProjectKey || strings.TrimSpace(detail.Name) == "" {
			return project, fmt.Errorf("%w: expected story %s/%s", errBindingNotFound, space.ProjectKey, item.LinkedStoryID)
		}
		detail.URL = cmp.Or(detail.URL, story.URL)
		story = detail
	}
	// A linked story maps a workspace, but does not authorize a Feishu chat or a recursive sync.
	repos, err := resolveRepos(ctx, cfg, story, "", "", "")
	if err != nil || len(repos) == 0 {
		return project, err
	}
	return b.saveBinding(ctx, story, bindingOptions{automatic: true, repos: repos})
}

func (b *Bridge) lookupChatName(ctx context.Context, mode config.ChannelMode, adapter gateway.ChannelAdapter, chatID string) (string, error) {
	if adapter == nil {
		var err error
		adapter, err = b.channel(mode)
		if err != nil {
			return "", err
		}
	}
	lookup, ok := adapter.(gateway.ChatInfoLookup)
	if !ok {
		return "", nil
	}
	chat, err := lookup.GetChatInfo(ctx, chatID)
	return chat.Name, err
}

func (b *Bridge) resolveStory(ctx context.Context, cfg config.Config, req BindRequest, chatName string) (meegle.StoryInfo, error) {
	switch {
	case req.StoryURL != "":
		decoded, err := b.meegle.DecodeURL(ctx, req.StoryURL)
		if err != nil {
			return meegle.StoryInfo{}, err
		}
		if decoded.WorkItemType != "story" || decoded.SimpleName == "" || decoded.WorkItemID == "" {
			return meegle.StoryInfo{}, fmt.Errorf("%w: storyUrl must point to a Meegle story", errInvalidBinding)
		}
		projects, err := b.meegle.SearchProjects(ctx, decoded.SimpleName)
		if err != nil {
			return meegle.StoryInfo{}, err
		}
		for _, project := range projects {
			if project.SimpleName == decoded.SimpleName && project.ProjectKey != "" {
				story, err := b.getProjectStory(ctx, project, decoded.WorkItemID)
				story.URL = req.StoryURL
				return story, err
			}
		}
		return meegle.StoryInfo{}, fmt.Errorf("%w: Meegle project %q", errBindingNotFound, decoded.SimpleName)
	case req.ProjectKey != "" && req.StoryID != "":
		return b.meegle.GetStory(ctx, req.ProjectKey, req.StoryID)
	case req.StoryID != "":
		return b.findStoryByID(ctx, cfg, req.ChatID, req.StoryID)
	default:
		return b.meegle.FindStoryByChatID(ctx, req.ChatID, chatName)
	}
}

func (b *Bridge) findStoryByID(ctx context.Context, cfg config.Config, chatID, storyID string) (meegle.StoryInfo, error) {
	checked := make(map[string]bool)
	var failures []error
	lookup := func(project meegle.ProjectInfo) (meegle.StoryInfo, bool) {
		if project.ProjectKey == "" || checked[project.ProjectKey] || ctx.Err() != nil {
			return meegle.StoryInfo{}, false
		}
		checked[project.ProjectKey] = true
		story, err := b.getProjectStory(ctx, project, storyID)
		if err != nil {
			failures = append(failures, err)
		}
		return story, err == nil && story.WorkItemID == storyID && story.Name != ""
	}
	for _, project := range cfg.Projects {
		if slices.Contains(project.FeishuChatIDs, chatID) {
			if story, ok := lookup(meegle.ProjectInfo{ProjectKey: project.MeegleProjectKey, SimpleName: project.MeegleSimpleName, Name: project.Name}); ok {
				return story, nil
			}
		}
	}
	items, err := b.meegle.ListMyWork(ctx, "todo")
	if err != nil {
		failures = append(failures, err)
	}
	for _, item := range items {
		if item.WorkItemType == "story" && item.WorkItemID == storyID {
			if story, ok := lookup(meegle.ProjectInfo{ProjectKey: item.ProjectKey}); ok {
				return story, nil
			}
		}
	}
	projects, err := b.meegle.SearchProjects(ctx, "")
	if err != nil {
		failures = append(failures, err)
	}
	for _, project := range projects {
		if story, ok := lookup(project); ok {
			return story, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return meegle.StoryInfo{}, err
	}
	return meegle.StoryInfo{}, errors.Join(
		fmt.Errorf("%w: Meegle story %q. Pass a story URL or a project key with the story ID", errBindingNotFound, storyID),
		errors.Join(failures...),
	)
}

func (b *Bridge) getProjectStory(ctx context.Context, project meegle.ProjectInfo, storyID string) (meegle.StoryInfo, error) {
	story, err := b.meegle.GetStory(ctx, project.ProjectKey, storyID)
	story.ProjectName = cmp.Or(story.ProjectName, project.Name)
	story.SimpleName = cmp.Or(story.SimpleName, project.SimpleName)
	return story, err
}

type bindingOptions struct {
	chatID        string
	workspaceRoot string
	repos         []config.BoundRepo
	automatic     bool
}

func (b *Bridge) saveBinding(ctx context.Context, story meegle.StoryInfo, opts bindingOptions) (config.BugProjectConfig, error) {
	b.configMu.Lock()
	defer b.configMu.Unlock()
	if err := b.reloadConfigLocked(); err != nil {
		return config.BugProjectConfig{}, err
	}
	if err := ctx.Err(); err != nil {
		return config.BugProjectConfig{}, err
	}
	cfg := b.currentConfig()
	index := slices.IndexFunc(cfg.Projects, func(project config.BugProjectConfig) bool {
		return project.MeegleProjectKey == story.ProjectKey && project.MeegleStoryID == story.WorkItemID
	})
	if index < 0 && opts.chatID != "" {
		// Upgrade only a unique legacy binding in this space. A chat may
		// legitimately own multiple different stories, even in one repo.
		for i, candidate := range cfg.Projects {
			if candidate.Archived || candidate.MeegleStoryID != "" ||
				(candidate.MeegleProjectKey != "" && candidate.MeegleProjectKey != story.ProjectKey) ||
				!slices.Contains(candidate.FeishuChatIDs, opts.chatID) {
				continue
			}
			if index >= 0 {
				index = -1
				break
			}
			index = i
		}
	}
	var project config.BugProjectConfig
	if index >= 0 {
		project = cfg.Projects[index]
		// A manual binding or disable during the resolver command takes precedence.
		if opts.automatic {
			if !project.Enabled || project.Archived {
				return config.BugProjectConfig{}, nil
			}
			if project.WorkspaceRoot != "" {
				return project, nil
			}
		}
	} else {
		digest := sha256.Sum256([]byte(story.ProjectKey + "\x00" + story.WorkItemID))
		project.ID = fmt.Sprintf("project_%x", digest[:12])
	}
	project.Name = cmp.Or(story.ProjectName, project.Name, story.Name)
	project.MeegleProjectKey, project.MeegleSimpleName = story.ProjectKey, story.SimpleName
	project.MeegleStoryID, project.MeegleStoryName, project.MeegleStoryURL = story.WorkItemID, story.Name, story.URL
	project.DeliveryMode = cmp.Or(project.DeliveryMode, config.DeliveryModeMergeAndPush)
	project.MeegleBugType = cmp.Or(project.MeegleBugType, "issue")
	project.RepoRole = cmp.Or(project.RepoRole, config.RepoRoleFrontend)
	project.Enabled = true
	if !opts.automatic {
		project.Archived = false
	}
	project.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if opts.chatID != "" && !slices.Contains(project.FeishuChatIDs, opts.chatID) {
		project.FeishuChatIDs = append(slices.Clone(project.FeishuChatIDs), opts.chatID)
	}
	selectBindingWorkspace(&project, opts.workspaceRoot, opts.repos)
	root, err := storyWorkspaceRoot(project)
	if err != nil {
		return config.BugProjectConfig{}, fmt.Errorf("prepare story workspace: %w", err)
	}
	project.StoryWorkspaceRoot = root
	cfg.Projects = slices.Clone(cfg.Projects)
	if index < 0 {
		cfg.Projects = append(cfg.Projects, project)
	} else {
		cfg.Projects[index] = project
	}
	_, err = b.saveConfig(cfg)
	return project, err
}

func selectBindingWorkspace(project *config.BugProjectConfig, workspaceRoot string, repos []config.BoundRepo) {
	if repos != nil {
		// A prior resolver match may no longer exist. Keep manually configured workspaces.
		if project.WorkspaceRoot != "" && slices.ContainsFunc(project.BoundRepos, func(repo config.BoundRepo) bool {
			return repo.WorkspaceRoot == project.WorkspaceRoot
		}) {
			project.WorkspaceRoot, project.TargetBranch = "", ""
		}
		project.BoundRepos = repos
	}
	if workspaceRoot != "" {
		workspaceRoot = filepath.Clean(workspaceRoot)
		if workspaceRoot != project.WorkspaceRoot {
			project.WorkspaceRoot, project.TargetBranch = workspaceRoot, ""
		}
		for _, repo := range project.BoundRepos {
			if repo.WorkspaceRoot != workspaceRoot {
				continue
			}
			project.TargetBranch = repo.Branch
			switch repo.RepoRole {
			case config.RepoRoleFrontend, config.RepoRoleFullstack, config.RepoRoleBackend:
				project.RepoRole = repo.RepoRole
			}
			break
		}
		return
	}
	for _, repo := range repos {
		if repo.WorkspaceRoot != "" && (repo.RepoRole == config.RepoRoleFrontend || repo.RepoRole == config.RepoRoleFullstack) {
			project.WorkspaceRoot, project.TargetBranch, project.RepoRole = repo.WorkspaceRoot, repo.Branch, repo.RepoRole
			return
		}
	}
}

func (b *Bridge) ArchiveProject(ctx context.Context, projectID string, archived bool) (config.BugProjectConfig, error) {
	if strings.TrimSpace(projectID) == "" {
		return config.BugProjectConfig{}, fmt.Errorf("%w: projectId is required", errInvalidBinding)
	}
	b.configMu.Lock()
	defer b.configMu.Unlock()
	if err := b.reloadConfigLocked(); err != nil {
		return config.BugProjectConfig{}, err
	}
	if err := ctx.Err(); err != nil {
		return config.BugProjectConfig{}, err
	}
	cfg := b.currentConfig()
	index := slices.IndexFunc(cfg.Projects, func(p config.BugProjectConfig) bool { return p.ID == projectID })
	if index < 0 {
		return config.BugProjectConfig{}, fmt.Errorf("%w: project %q", errBindingNotFound, projectID)
	}
	project := cfg.Projects[index]
	reenable := !archived && project.MeegleProjectKey != "" && !project.Enabled
	if project.Archived != archived || reenable {
		project.Archived = archived
		if reenable {
			project.Enabled = true
		}
		project.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		cfg.Projects = slices.Clone(cfg.Projects)
		cfg.Projects[index] = project
		if _, err := b.saveConfig(cfg); err != nil {
			return config.BugProjectConfig{}, err
		}
	}
	return snapshotProject(cfg.Projects[index]), nil
}

func (b *Bridge) UnbindProject(ctx context.Context, req UnbindRequest) (UnbindResult, error) {
	if req.ChatID == "" && req.ProjectID == "" {
		return UnbindResult{}, fmt.Errorf("%w: provide chatId or projectId", errInvalidBinding)
	}
	b.configMu.Lock()
	defer b.configMu.Unlock()
	if err := b.reloadConfigLocked(); err != nil {
		return UnbindResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return UnbindResult{}, err
	}
	cfg := b.currentConfig()
	result := UnbindResult{ProjectID: req.ProjectID, RemovedChatIDs: []string{}}
	if req.ProjectID != "" && !slices.ContainsFunc(cfg.Projects, func(p config.BugProjectConfig) bool { return p.ID == req.ProjectID }) {
		return UnbindResult{}, fmt.Errorf("%w: project %q", errBindingNotFound, req.ProjectID)
	}
	cfg.Projects = slices.Clone(cfg.Projects)
	changed := false
	if req.ChatID != "" && slices.Contains(cfg.AllowedChatIDs, req.ChatID) {
		cfg.AllowedChatIDs = removeChat(cfg.AllowedChatIDs, req.ChatID)
		changed = true
	}
	for i := range cfg.Projects {
		project := &cfg.Projects[i]
		if req.ProjectID != "" && project.ID != req.ProjectID {
			continue
		}
		if req.ChatID == "" {
			result.RemovedChatIDs = append(result.RemovedChatIDs, project.FeishuChatIDs...)
			project.Enabled, project.FeishuChatIDs = false, nil
		} else {
			if !slices.Contains(project.FeishuChatIDs, req.ChatID) {
				continue
			}
			project.FeishuChatIDs = removeChat(project.FeishuChatIDs, req.ChatID)
		}
		if !project.Archived && (req.ChatID == "" || (project.MeegleStoryID != "" && len(project.FeishuChatIDs) == 0)) {
			project.Archived = true
			result.ArchivedProjectIDs = append(result.ArchivedProjectIDs, project.ID)
		}
		project.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		changed = true
	}
	if req.ChatID == "" {
		result.Message = fmt.Sprintf("Project %s is archived and disabled and its chats are unbound.", req.ProjectID)
	} else if changed {
		result.RemovedChatIDs = append(result.RemovedChatIDs, req.ChatID)
		result.Message = fmt.Sprintf("Unbound chat %s.", req.ChatID)
		if len(result.ArchivedProjectIDs) > 0 {
			result.Message += " Archived stories: " + strings.Join(result.ArchivedProjectIDs, ", ") + "."
		}
	} else {
		result.Message = fmt.Sprintf("Chat %s is already unbound.", req.ChatID)
	}
	if !changed {
		return result, nil
	}
	_, err := b.saveConfig(cfg)
	return result, err
}

func removeChat(chatIDs []string, chatID string) []string {
	return slices.DeleteFunc(slices.Clone(chatIDs), func(id string) bool { return id == chatID })
}
