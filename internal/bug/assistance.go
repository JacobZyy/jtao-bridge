package bug

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

// InAssistScope also gates board reads after a configuration change.
func InAssistScope(projects []config.BugProjectConfig, card store.BugCard) bool {
	for _, p := range projects {
		if !p.Enabled || p.Archived || p.MeegleProjectKey == "" || p.MeegleProjectKey != card.MeegleProjectKey {
			continue
		}
		if p.MeegleStoryID != "" {
			if p.MeegleStoryID == card.MeegleStoryID {
				return true
			}
		} else if p.MeegleStoryName == "" || p.MeegleStoryName == card.MeegleStoryName {
			return true
		}
	}
	return false
}

type userReader interface {
	CurrentUser(context.Context) (meegle.UserInfo, error)
}

// Read the identity once per sync, including when the lookup fails.
type syncIdentity struct {
	source userReader
	read   bool
	me     meegle.UserInfo
	err    error
}

func (id *syncIdentity) current(ctx context.Context) (meegle.UserInfo, error) {
	if !id.read {
		id.read = true
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		id.me, id.err = id.source.CurrentUser(readCtx)
		id.me.UserKey = strings.TrimSpace(id.me.UserKey)
		id.me.Email = strings.TrimSpace(id.me.Email)
		if id.err == nil && id.me.UserKey == "" && id.me.Email == "" {
			id.err = errors.New("missing Meegle user identity")
		}
	}
	return id.me, id.err
}

func assignment(me meegle.UserInfo, operators []meegle.UserInfo) (mine bool, names []string) {
	seen := map[string]bool{}
	for _, user := range operators {
		if (me.UserKey != "" && me.UserKey == strings.TrimSpace(user.UserKey)) ||
			(me.Email != "" && strings.EqualFold(me.Email, strings.TrimSpace(user.Email))) {
			mine = true
		}
		if name := strings.TrimSpace(user.Name); name != "" && !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	return
}
