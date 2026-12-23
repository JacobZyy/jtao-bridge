package boundary

import (
	"bufio"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type Report struct {
	Title          string   `json:"title"`
	Description    string   `json:"description"`
	ExtraContext   string   `json:"extraContext"`
	AttachmentText []string `json:"attachmentText,omitempty"`
	ImagePaths     []string `json:"imagePaths,omitempty"`
	Logs           []string `json:"logs,omitempty"`
}

type Result struct {
	Verdict             store.BoundaryVerdict  `json:"verdict"`
	Reason              string                 `json:"reason"`
	Summary             string                 `json:"summary"`
	TargetWorkspaceRoot string                 `json:"targetWorkspaceRoot,omitempty"`
	MatchedRepos        []store.BugMatchedRepo `json:"matchedRepos,omitempty"`
	EvidenceRefs        []string               `json:"evidenceRefs"`
	HandoffDraft        string                 `json:"handoffDraft"`
	RootCauseDraft      string                 `json:"rootCauseDraft,omitempty"`
	SolutionDraft       string                 `json:"solutionDraft,omitempty"`
	DecisionQuestions   []string               `json:"decisionQuestions"`
}

type VerificationRequest struct {
	RepoRole        config.RepoRole `json:"repoRole"`
	CandidateRepos  []CandidateRepo `json:"candidateRepos,omitempty"`
	ReferenceRepos  []CandidateRepo `json:"referenceRepos,omitempty"`
	OwnedPaths      []string        `json:"ownedPaths"`
	APIClientPaths  []string        `json:"apiClientPaths"`
	MeegleRoleHints []string        `json:"meegleRoleHints"`
	Signals         Signals         `json:"signals"`
	Report          Report          `json:"report"`
}

type Verifier interface {
	Verify(context.Context, string, VerificationRequest) ([]byte, error)
}

type Classifier struct {
	verifier Verifier
}

func New(verifier Verifier) *Classifier {
	if verifier == nil {
		verifier = NewCodexVerifier("", nil)
	}
	return &Classifier{verifier: verifier}
}

func (c *Classifier) Classify(ctx context.Context, project config.BugProjectConfig, report Report) Result {
	candidates, references := rankCandidateRepos(report, project)
	if len(candidates) == 0 {
		return needsHuman("No frontend workspace is mapped to this report.", "Which frontend workspace owns the affected behavior?")
	}
	cdRoot := candidates[0].WorkspaceRoot
	if info, err := os.Stat(project.StoryWorkspaceRoot); err == nil && info.IsDir() {
		cdRoot = project.StoryWorkspaceRoot
	}

	signals := ExtractSignals(report)
	raw, err := c.verifier.Verify(ctx, cdRoot, VerificationRequest{
		RepoRole: project.RepoRole, OwnedPaths: project.OwnedPaths, APIClientPaths: project.APIClientPaths,
		CandidateRepos: candidates, ReferenceRepos: references,
		MeegleRoleHints: project.MeegleRoleHints, Signals: signals, Report: report,
	})
	if err != nil {
		return inconclusive(signals, "Read-only code verification failed. "+err.Error())
	}
	result, err := decodeVerification(raw)
	if err != nil {
		return inconclusive(signals, "Read-only code verification returned invalid evidence. "+err.Error())
	}
	if result.TargetWorkspaceRoot == "" && len(candidates) == 1 {
		result.TargetWorkspaceRoot = candidates[0].WorkspaceRoot
	}
	selected, matches := result.resolveRepos(candidates, references)
	result.MatchedRepos = matches
	if result.TargetWorkspaceRoot == "" && result.Verdict == store.BoundaryNeedsHuman && len(result.EvidenceRefs) == 0 {
		return result.Result
	}
	if selected.WorkspaceRoot == "" {
		return needsHuman("The finding did not identify a mapped frontend repository.", "Which candidate repository owns the affected behavior?")
	}
	result.TargetWorkspaceRoot = selected.WorkspaceRoot
	root, err := os.OpenRoot(selected.WorkspaceRoot)
	if err != nil {
		return needsHuman("The selected workspace could not be opened.", "Can you confirm the workspace is readable?")
	}
	defer root.Close()
	paths := project.OwnedPaths
	if result.Verdict == store.BoundaryOutOfScopeBackend {
		paths = project.APIClientPaths
	}
	for i, ref := range result.EvidenceRefs {
		name, ok := sourceLine(root, ref)
		if !ok || (i == 0 && result.Verdict != store.BoundaryNeedsHuman && !ownsPath(paths, name)) {
			return inconclusive(signals, "The cited source line could not be confirmed within the workspace ownership manifest.")
		}
	}
	if result.Verdict == store.BoundaryFrontendLocal && len(signals.Backend) > 0 && result.ContractFinding != frontendFixOnly {
		return inconclusive(signals, "The verified frontend finding did not account for the backend symptoms.")
	}
	return result.Result
}

func sourceLine(root *os.Root, ref string) (string, bool) {
	location, ok := strings.CutPrefix(ref, "file:")
	separator := strings.LastIndexByte(location, ':')
	if !ok || separator < 1 {
		return "", false
	}
	name := location[:separator]
	lineText := location[separator+1:]
	line, err := strconv.Atoi(lineText)
	if err != nil || line < 1 || strconv.Itoa(line) != lineText || !fs.ValidPath(name) || strings.ContainsAny(name, ":\\\r\n") {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(root.Name(), name))
	if err != nil {
		return "", false
	}
	relative, err := filepath.Rel(root.Name(), resolved)
	// Cite the actual source path so a symlink cannot broaden project ownership.
	if err != nil || filepath.ToSlash(relative) != name {
		return "", false
	}
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	file, err := root.Open(name)
	if err != nil {
		return "", false
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	lines.Buffer(nil, 1<<20)
	for i := 1; lines.Scan(); i++ {
		if i == line {
			return name, strings.TrimSpace(lines.Text()) != ""
		}
	}
	return "", false
}

func ownsPath(prefixes []string, name string) bool {
	// sourceLine already verified the file inside the selected workspace.
	if len(prefixes) == 0 {
		return true
	}
	for _, prefix := range prefixes {
		if filepath.IsLocal(prefix) {
			path := filepath.ToSlash(filepath.Clean(prefix))
			if path == "." || name == path || strings.HasPrefix(name, path+"/") {
				return true
			}
		}
	}
	return false
}

func inconclusive(signals Signals, reason string) Result {
	if len(signals.Backend) > 0 {
		return needsHuman(reason, "What request and response reproduce the failure?", "What does the backend contract specify for that request?")
	}
	return needsHuman(reason, "Which screen and steps reproduce the issue?", "Can you share the relevant browser error or source location?")
}

func needsHuman(reason string, questions ...string) Result {
	return Result{
		Verdict: store.BoundaryNeedsHuman, Reason: reason, Summary: reason,
		EvidenceRefs: []string{}, DecisionQuestions: questions,
	}
}
