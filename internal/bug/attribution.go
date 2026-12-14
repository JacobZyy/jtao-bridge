package bug

import (
	"cmp"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

// ProjectForCard resolves stored identity before considering the source chat.
// Archived mappings remain valid for historical cards. A workspace or a space
// alone cannot distinguish stories, and an unknown link must not fall back to chat.
func ProjectForCard(projects []config.BugProjectConfig, card store.BugCard) (config.BugProjectConfig, bool) {
	if card.MeegleStoryID == "" && card.ProjectID == "" {
		project := inboundProject(projects, card.SourceChatID)
		if card.MeegleProjectKey != "" && card.MeegleProjectKey != project.MeegleProjectKey {
			return config.BugProjectConfig{}, false
		}
		return project, project.ID != ""
	}
	var match config.BugProjectConfig
	for _, project := range projects {
		if !project.Enabled {
			continue
		}
		if card.MeegleStoryID != "" {
			if project.MeegleProjectKey != card.MeegleProjectKey || project.MeegleStoryID != card.MeegleStoryID {
				continue
			}
		} else if project.ID != card.ProjectID || (card.MeegleProjectKey != "" && project.MeegleProjectKey != card.MeegleProjectKey) {
			continue
		}
		if match.ID != "" {
			return config.BugProjectConfig{}, false
		}
		match = project
	}
	return match, match.ID != ""
}

func setCardStory(card *store.BugCard, project config.BugProjectConfig) {
	if project.MeegleStoryID != "" {
		card.ProjectID = project.ID
		card.MeegleStoryID = project.MeegleStoryID
		card.MeegleStoryName = cmp.Or(card.MeegleStoryName, project.MeegleStoryName)
	}
}

// A query can omit the optional linked-story column. Keep a known link in that
// case, but drop stale local mapping and name data when the upstream ID changes.
func attributeStory(projects []config.BugProjectConfig, card *store.BugCard, storyID, name string) config.BugProjectConfig {
	if storyID != "" {
		if storyID != card.MeegleStoryID {
			card.MeegleStoryName = ""
		}
		card.MeegleStoryID, card.MeegleStoryName, card.ProjectID = storyID, cmp.Or(name, card.MeegleStoryName), ""
	}
	project, _ := ProjectForCard(projects, *card)
	setCardStory(card, project)
	return project
}
