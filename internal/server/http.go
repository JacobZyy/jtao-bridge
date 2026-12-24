package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const maxRequestBytes = 1 << 20

func (b *Bridge) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, b.Health(r.Context()))
	})
	overview := func(w http.ResponseWriter, r *http.Request) {
		snapshot, err := b.Overview(r.Context())
		writeResult(w, snapshot, err)
	}
	mux.HandleFunc("GET /api/bugs/overview", overview)
	mux.HandleFunc("GET /api/bugs/snapshot", overview)
	mux.HandleFunc("GET /api/bugs/events", func(w http.ResponseWriter, r *http.Request) {
		b.events(w, r, 20*time.Second)
	})
	mux.HandleFunc("GET /api/bugs/detail", b.bugDetail)
	mux.HandleFunc("GET /api/bugs/image", b.bugImage)
	mux.HandleFunc("GET /api/bugs/resolve-fields", b.resolveFields)
	mux.HandleFunc("POST /api/bugs/sync", b.syncBugs)
	mux.HandleFunc("POST /api/bugs/triage-result", func(w http.ResponseWriter, r *http.Request) {
		req, ok := readRequest[bug.RecordTriageResultRequest](w, r, false)
		if !ok || !requireBugID(w, req.BugID) {
			return
		}
		card, err := b.RecordTriageResult(r.Context(), req)
		writeResult(w, card, err)
	})
	mux.HandleFunc("POST /api/bugs/triage", b.triageBug)
	mux.HandleFunc("POST /api/bugs/dispatch-fix", b.dispatchFix)
	mux.HandleFunc("POST /api/bugs/threads/link", linkHandler(b.linkThread))
	mux.HandleFunc("POST /api/bugs/threads/unlink", linkHandler(b.unlinkThread))
	mux.HandleFunc("POST /api/bugs/workitems/link", linkHandler(b.LinkWorkItem))
	mux.HandleFunc("POST /api/bugs/workitems/unlink", linkHandler(b.unlinkWorkItem))
	mux.HandleFunc("POST /api/bugs/move", b.moveBug)
	mux.HandleFunc("POST /api/bugs/resolve", b.resolveBug)
	mux.HandleFunc("GET /api/bugs/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, wireConfig(b.currentConfig()))
	})
	mux.HandleFunc("POST /api/bugs/config", b.updateConfig)
	mux.HandleFunc("POST /api/bugs/projects/bind", b.bindBugProject)
	mux.HandleFunc("POST /api/bugs/projects/archive", b.archiveBugProject)
	mux.HandleFunc("POST /api/bugs/projects/unbind", b.unbindBugProject)
	mux.HandleFunc("POST /api/bot/toggle", b.toggleBot)
	mux.HandleFunc("POST /api/bot/register/start", b.startBotRegistration)
	mux.HandleFunc("GET /api/bot/register/status", b.botRegistrationStatus)
	return mux
}

func linkHandler[T any](change func(context.Context, T) (store.BugCardWithLinks, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, ok := readRequest[T](w, r, false)
		if !ok {
			return
		}
		card, err := change(r.Context(), req)
		writeResult(w, card, err)
	}
}

func (b *Bridge) syncBugs(w http.ResponseWriter, r *http.Request) {
	req, ok := readRequest[bug.SyncRequest](w, r, true)
	if !ok {
		return
	}
	result, err := b.Sync(r.Context(), req)
	writeResult(w, result, err)
}

func (b *Bridge) triageBug(w http.ResponseWriter, r *http.Request) {
	req, ok := readRequest[bug.TriageRequest](w, r, false)
	if !ok || !requireBugID(w, req.BugID) {
		return
	}
	card, err := b.Triage(r.Context(), req)
	writeResult(w, card, err)
}

func (b *Bridge) dispatchFix(w http.ResponseWriter, r *http.Request) {
	req, ok := readRequest[bug.DispatchRequest](w, r, false)
	if !ok || !requireBugID(w, req.BugID) {
		return
	}
	card, err := b.DispatchFix(r.Context(), req)
	writeResult(w, card, err)
}

func (b *Bridge) moveBug(w http.ResponseWriter, r *http.Request) {
	req, ok := readRequest[bug.MoveRequest](w, r, false)
	if !ok || !requireBugID(w, req.BugID) {
		return
	}
	if req.TargetColumn == store.ColumnResolved {
		writeError(w, http.StatusBadRequest, errors.New("use POST /api/bugs/resolve to resolve a bug"))
		return
	}
	defer b.notify()
	card, err := b.engine.MoveBug(r.Context(), req)
	if err != nil {
		writeResult(w, nil, err)
		return
	}
	result, err := b.CardWithLinks(r.Context(), card)
	writeResult(w, result, err)
}

func (b *Bridge) resolveBug(w http.ResponseWriter, r *http.Request) {
	input, ok := readRequest[struct {
		bug.ResolveRequest
		ReplyInChat *bool `json:"replyInChat"`
	}](w, r, false)
	if !ok || !requireBugID(w, input.BugID) {
		return
	}
	if input.ReplyInChat == nil {
		writeError(w, http.StatusBadRequest, errors.New("replyInChat is required"))
		return
	}
	req := input.ResolveRequest
	req.ReplyInChat = *input.ReplyInChat
	if err := req.Validate(); err != nil {
		writeResult(w, nil, err)
		return
	}
	resolver := b.Resolver()
	target, err := resolver.ResolutionTarget(r.Context(), req)
	if err != nil {
		writeResult(w, nil, err)
		return
	}
	defer b.notify()
	var card store.BugCard
	err = gateway.WithHTTPResolution(r, target, func(approval *gateway.HumanApprovalToken) error {
		var err error
		card, err = resolver.ResolveBug(r.Context(), req, approval)
		return err
	})
	if err != nil && !errors.Is(err, bug.ErrResolutionSyncFailed) {
		writeResult(w, nil, err)
		return
	}
	result, err := b.CardWithLinks(r.Context(), card)
	writeResult(w, result, err)
}

func (b *Bridge) updateConfig(w http.ResponseWriter, r *http.Request) {
	patch, ok := readRequest[struct {
		OwnerOpenID               *string                    `json:"ownerOpenId"`
		AllowedChatIDs            *[]string                  `json:"allowedChatIds"`
		ChannelMode               *config.ChannelMode        `json:"channelMode"`
		BotEnabled                *bool                      `json:"botEnabled"`
		MeeglePollIntervalMinutes *int                       `json:"meeglePollIntervalMinutes"`
		GroupChatMuted            *bool                      `json:"groupChatMuted"`
		Projects                  *[]config.BugProjectConfig `json:"projects"`
		RepoResolverCommand       *[]string                  `json:"repoResolverCommand"`
		WorkspaceRoots            *[]string                  `json:"workspaceRoots"`
	}](w, r, false)
	if !ok {
		return
	}
	b.configMu.Lock()
	if err := b.reloadConfigLocked(); err != nil {
		b.configMu.Unlock()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	cfg := b.currentConfig()
	if patch.OwnerOpenID != nil {
		cfg.OwnerOpenID = *patch.OwnerOpenID
	}
	if patch.AllowedChatIDs != nil {
		cfg.AllowedChatIDs = *patch.AllowedChatIDs
	}
	if patch.ChannelMode != nil {
		cfg.ChannelMode = *patch.ChannelMode
	}
	if patch.BotEnabled != nil {
		cfg.BotEnabled = *patch.BotEnabled
	}
	if patch.MeeglePollIntervalMinutes != nil {
		cfg.MeeglePollIntervalMinutes = patch.MeeglePollIntervalMinutes
	}
	if patch.GroupChatMuted != nil {
		cfg.GroupChatMuted = patch.GroupChatMuted
	}
	if patch.Projects != nil {
		previous := make(map[string]config.BugProjectConfig, len(cfg.Projects))
		for _, project := range cfg.Projects {
			previous[project.ID] = project
		}
		cfg.Projects = *patch.Projects
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for i := range cfg.Projects {
			project := &cfg.Projects[i]
			old, exists := previous[project.ID]
			// Ignore derived workspace paths and client-supplied timestamps.
			old.StoryWorkspaceRoot = project.StoryWorkspaceRoot
			project.UpdatedAt = old.UpdatedAt
			if !exists || !reflect.DeepEqual(wireProject(old), wireProject(*project)) {
				project.UpdatedAt = now
			}
		}
	}
	if patch.RepoResolverCommand != nil {
		cfg.RepoResolverCommand = *patch.RepoResolverCommand
	}
	if patch.WorkspaceRoots != nil {
		cfg.WorkspaceRoots = *patch.WorkspaceRoots
	}
	if err := cfg.Validate(); err != nil {
		b.configMu.Unlock()
		writeError(w, http.StatusBadRequest, err)
		return
	}
	stopped, err := b.saveConfig(cfg)
	b.configMu.Unlock()
	if stopped != nil {
		<-stopped
	}
	writeResult(w, wireConfig(cfg), err)
}

func (b *Bridge) bindBugProject(w http.ResponseWriter, r *http.Request) {
	req, ok := readRequest[BindRequest](w, r, false)
	if !ok {
		return
	}
	result, err := b.BindProject(r.Context(), req)
	writeResult(w, result, err)
}

func (b *Bridge) archiveBugProject(w http.ResponseWriter, r *http.Request) {
	req, ok := readRequest[struct {
		ProjectID string `json:"projectId"`
		Archived  *bool  `json:"archived"`
	}](w, r, false)
	if !ok {
		return
	}
	if req.Archived == nil {
		writeError(w, http.StatusBadRequest, errors.New("archived is required"))
		return
	}
	project, err := b.ArchiveProject(r.Context(), req.ProjectID, *req.Archived)
	writeResult(w, project, err)
}

func (b *Bridge) unbindBugProject(w http.ResponseWriter, r *http.Request) {
	req, ok := readRequest[UnbindRequest](w, r, false)
	if !ok {
		return
	}
	result, err := b.UnbindProject(r.Context(), req)
	writeResult(w, result, err)
}

func (b *Bridge) toggleBot(w http.ResponseWriter, r *http.Request) {
	input, ok := readRequest[struct {
		Enabled *bool `json:"enabled"`
	}](w, r, false)
	if !ok {
		return
	}
	if input.Enabled == nil {
		writeError(w, http.StatusBadRequest, errors.New("enabled is required"))
		return
	}
	b.configMu.Lock()
	cfg := b.currentConfig()
	cfg.BotEnabled = *input.Enabled
	if err := cfg.Validate(); err != nil {
		b.configMu.Unlock()
		writeError(w, http.StatusBadRequest, err)
		return
	}
	stopped, err := b.saveConfig(cfg)
	b.configMu.Unlock()
	if stopped != nil {
		<-stopped
	}
	writeResult(w, input, err)
}

func requireBugID(w http.ResponseWriter, bugID string) bool {
	if strings.TrimSpace(bugID) == "" {
		writeError(w, http.StatusBadRequest, errors.New("bugId is required"))
		return false
	}
	return true
}

func readRequest[T any](w http.ResponseWriter, r *http.Request, emptyOK bool) (T, bool) {
	var zero T
	if header := r.Header.Get("Content-Type"); header != "" || r.Header.Get("Origin") != "" {
		mediaType, _, err := mime.ParseMediaType(header)
		if err != nil || mediaType != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, errors.New("request body must be application/json"))
			return zero, false
		}
	}
	if r.Body == nil {
		r.Body = http.NoBody
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	var input *T
	err := decoder.Decode(&input)
	if emptyOK && errors.Is(err, io.EOF) {
		return zero, true
	}
	if err != nil {
		writeDecodeError(w, err)
		return zero, false
	}
	if input == nil {
		writeError(w, http.StatusBadRequest, errors.New("request body must be a JSON object"))
		return zero, false
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("request body contains multiple JSON values")
		}
		writeDecodeError(w, err)
		return zero, false
	}
	return *input, true
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var sizeErr *http.MaxBytesError
	if errors.As(err, &sizeErr) {
		writeError(w, http.StatusRequestEntityTooLarge, err)
		return
	}
	writeError(w, http.StatusBadRequest, fmt.Errorf("decode request: %w", err))
}

func writeResult(w http.ResponseWriter, result any, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, result)
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, bug.ErrSyncProject), errors.Is(err, errBindingNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, errInvalidLink), errors.Is(err, bug.ErrInvalidTransition), errors.Is(err, bug.ErrInvalidResolution),
		errors.Is(err, bug.ErrUnsafeDispatch), errors.Is(err, bug.ErrInvalidDeliveryMode), errors.Is(err, errInvalidBinding):
		writeError(w, http.StatusBadRequest, err)
	case errors.Is(err, gateway.ErrHumanApprovalRequired):
		writeError(w, http.StatusForbidden, err)
	default:
		writeError(w, http.StatusInternalServerError, err)
	}
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}
