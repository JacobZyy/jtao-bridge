package boundary

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type verifyFunc func(context.Context, string, VerificationRequest) ([]byte, error)

func (f verifyFunc) Verify(ctx context.Context, root string, req VerificationRequest) ([]byte, error) {
	return f(ctx, root, req)
}

func testProject(t *testing.T) config.BugProjectConfig {
	t.Helper()
	root := t.TempDir()
	for _, path := range []string{"src/Button.tsx", "src/api/items.ts", "src-other/Button.tsx"} {
		name := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("// fixture\nconst source = fetch('/items')\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return config.BugProjectConfig{
		WorkspaceRoot: root, RepoRole: config.RepoRoleFrontend, OwnedPaths: []string{"src/"},
		APIClientPaths: []string{"src/api/"}, MeegleRoleHints: []string{"Web UI"},
	}
}

func realPath(t *testing.T, path string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func withTarget(raw, path string) string {
	target, _ := json.Marshal(path)
	return strings.TrimSuffix(raw, "}") + `,"targetWorkspaceRoot":` + string(target) + "}"
}

func withMatches(raw string, matches ...map[string]string) string {
	data, _ := json.Marshal(matches)
	return strings.TrimSuffix(raw, "}") + `,"matchedRepos":` + string(data) + "}"
}

const frontendJSON = `{"verdict":"frontend_local","reason":"Button state discards the saved selection","summary":"Restore the selected option","evidenceRefs":["file:src/Button.tsx:2"],"handoffDraft":"","decisionQuestions":[],"contractFinding":"not_involved"}`
const backendJSON = `{"verdict":"out_of_scope_backend","reason":"The API request agrees with the contract and its response is HTTP 502","summary":"Items endpoint returned HTTP 502","evidenceRefs":["file:src/api/items.ts:2"],"handoffDraft":"Inspect the items RPC behind GET /items and compare the failing response","decisionQuestions":[],"contractFinding":"frontend_complies"}`
const humanJSON = `{"verdict":"needs_human","reason":"The API contract is unavailable","summary":"Need the expected response shape","evidenceRefs":[],"handoffDraft":"","decisionQuestions":["Which response schema applies to this request?"],"contractFinding":"uncertain"}`

func TestClassifierUsesManifestSignalsAndVerifiedSource(t *testing.T) {
	project := testProject(t)
	report := Report{Title: "Checkout TypeError", Description: "The frontend sends the wrong request parameter.", AttachmentText: []string{"HTTP 403 Forbidden"}}
	verifiedJSON := strings.Replace(frontendJSON, "not_involved", "frontend_fix_only", 1)
	for _, role := range []config.RepoRole{config.RepoRoleFrontend, config.RepoRoleFullstack} {
		project.RepoRole = role
		got := New(verifyFunc(func(_ context.Context, root string, req VerificationRequest) ([]byte, error) {
			canonical, err := filepath.EvalSymlinks(project.WorkspaceRoot)
			if err != nil || root != canonical {
				t.Fatalf("workspace %q, want %q (%v)", root, canonical, err)
			}
			if req.RepoRole != role || !slices.Equal(req.OwnedPaths, project.OwnedPaths) ||
				!slices.Equal(req.APIClientPaths, project.APIClientPaths) || !slices.Equal(req.MeegleRoleHints, project.MeegleRoleHints) {
				t.Fatalf("verifier did not receive the workspace manifest: %+v", req)
			}
			if !reflect.DeepEqual(req.Report, report) || len(req.Signals.Backend) != 1 || len(req.Signals.Frontend) != 2 {
				t.Fatalf("verifier did not receive the report and both signal tiers: %+v", req)
			}
			return []byte(verifiedJSON), nil
		})).Classify(t.Context(), project, report)
		if got.Verdict != store.BoundaryFrontendLocal || got.TargetWorkspaceRoot != realPath(t, project.WorkspaceRoot) ||
			!slices.Equal(got.EvidenceRefs, []string{"file:src/Button.tsx:2"}) {
			t.Fatalf("frontend verdict: %+v", got)
		}
	}
}

func TestClassifierFiltersCandidatesAndChoosesWorkingDirectory(t *testing.T) {
	project := testProject(t)
	project.Name, project.TargetBranch = "desktop", "release/desktop"
	mobile := testProject(t).WorkspaceRoot
	shared := testProject(t).WorkspaceRoot
	alias := filepath.Join(t.TempDir(), "mobile")
	if err := os.Symlink(mobile, alias); err != nil {
		t.Fatal(err)
	}
	project.BoundRepos = []config.BoundRepo{
		{Name: "duplicate", WorkspaceRoot: project.WorkspaceRoot},
		{Name: "mobile", Branch: "release/mobile", WorkspaceRoot: alias},
		{Name: "alias", WorkspaceRoot: mobile, RepoRole: config.RepoRoleFrontend},
		{Name: "shared", WorkspaceRoot: shared, RepoRole: config.RepoRoleFullstack},
		{Name: "api", WorkspaceRoot: t.TempDir(), RepoRole: config.RepoRoleBackend},
		{Name: "unknown", WorkspaceRoot: t.TempDir(), RepoRole: "unknown"},
		{Name: "missing", WorkspaceRoot: filepath.Join(mobile, "missing")},
		{Name: "file", WorkspaceRoot: filepath.Join(mobile, "src/Button.tsx")},
		{Name: "relative", WorkspaceRoot: "."},
		{Name: "remote", RepoRole: config.RepoRoleFrontend},
	}
	want := []CandidateRepo{
		{Name: "desktop", WorkspaceRoot: realPath(t, project.WorkspaceRoot), Branch: "release/desktop", RepoRole: config.RepoRoleFrontend},
		{Name: "mobile", WorkspaceRoot: realPath(t, mobile), Branch: "release/mobile", RepoRole: config.RepoRoleFrontend},
		{Name: "shared", WorkspaceRoot: realPath(t, shared), RepoRole: config.RepoRoleFullstack},
	}
	story := t.TempDir()
	for _, tc := range []struct{ storyRoot, cd string }{
		{story, story}, {"", want[0].WorkspaceRoot},
		{filepath.Join(story, "missing"), want[0].WorkspaceRoot},
		{filepath.Join(mobile, "src/Button.tsx"), want[0].WorkspaceRoot},
	} {
		project.StoryWorkspaceRoot = tc.storyRoot
		got := New(verifyFunc(func(_ context.Context, root string, req VerificationRequest) ([]byte, error) {
			if root != tc.cd || !slices.Equal(req.CandidateRepos, want) {
				t.Fatalf("cd = %q, candidates = %+v, want %q and %+v", root, req.CandidateRepos, tc.cd, want)
			}
			return []byte(withTarget(frontendJSON, alias)), nil
		})).Classify(t.Context(), project, Report{})
		if got.Verdict != store.BoundaryFrontendLocal || got.TargetWorkspaceRoot != want[1].WorkspaceRoot {
			t.Fatalf("selected repo = %+v", got)
		}
	}
}

func TestRankCandidateReposUsesBindingAndReportHints(t *testing.T) {
	project := testProject(t)
	project.Name = "Story title"
	basket := filepath.Join(t.TempDir(), "basket")
	if err := os.Mkdir(basket, 0o700); err != nil {
		t.Fatal(err)
	}
	project.BoundRepos = []config.BoundRepo{
		{Name: "desktop", WorkspaceRoot: project.WorkspaceRoot, RepoRole: config.RepoRoleFullstack, Branch: "preview"},
		{Name: "other", WorkspaceRoot: t.TempDir()},
		{Name: "account", WorkspaceRoot: t.TempDir(), RepoRole: config.RepoRoleFullstack},
		{Name: "shared", WorkspaceRoot: basket},
		{Name: "shop_checkout-ui", WorkspaceRoot: t.TempDir()},
		{Name: "fallback", WorkspaceRoot: t.TempDir(), RepoRole: config.RepoRoleBackend},
		{Name: "inventory", WorkspaceRoot: t.TempDir(), RepoRole: config.RepoRoleBackend},
		{Name: "billing", WorkspaceRoot: t.TempDir(), RepoRole: config.RepoRoleBackend},
		{Name: "checkout-api", WorkspaceRoot: t.TempDir(), RepoRole: config.RepoRoleBackend},
		{Name: "checkout", WorkspaceRoot: filepath.Join(basket, "missing"), RepoRole: config.RepoRoleBackend},
		{Name: "checkout", RepoRole: config.RepoRoleBackend},
	}
	before := slices.Clone(project.BoundRepos)
	names := func(repos []CandidateRepo) []string {
		var names []string
		for _, repo := range repos {
			names = append(names, repo.Name)
		}
		return names
	}
	for _, prefix := range []string{"[Checkout]", "【CHECKOUT】", "checkout:", "[issue][checkout]"} {
		report := Report{Title: prefix + " account does not load", Description: "Open the basket and check billing"}
		candidates, references := rankCandidateRepos(report, project)
		if !slices.Equal(names(candidates), []string{"shop_checkout-ui", "account", "shared", "desktop", "other"}) ||
			!slices.Equal(names(references), []string{"checkout-api", "billing", "fallback"}) {
			t.Errorf("prefix %q: frontend %v, references %v", prefix, names(candidates), names(references))
		}
	}
	candidates, _ := rankCandidateRepos(Report{}, project)
	if !slices.Equal(names(candidates), []string{"desktop", "other", "account", "shared", "shop_checkout-ui"}) ||
		candidates[0].RepoRole != config.RepoRoleFullstack || candidates[0].Branch != "preview" ||
		!slices.Equal(project.BoundRepos, before) {
		t.Fatalf("binding order changed: %+v, %+v", candidates, project.BoundRepos)
	}
}

func TestClassifierMatchesAreLimitedToVerifiedBindings(t *testing.T) {
	project := testProject(t)
	project.Name = "default"
	project.OwnedPaths, project.APIClientPaths = nil, nil
	ui := testProject(t).WorkspaceRoot
	api := testProject(t).WorkspaceRoot
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(api, alias); err != nil {
		t.Fatal(err)
	}
	project.BoundRepos = []config.BoundRepo{
		{Name: "panel", WorkspaceRoot: ui, RepoRole: config.RepoRoleFullstack, Branch: "feature"},
		{Name: "alias", WorkspaceRoot: alias},
		{Name: "service", WorkspaceRoot: api, RepoRole: config.RepoRoleBackend, Branch: "stable"},
		{Name: "other", WorkspaceRoot: t.TempDir()},
	}
	if _, ok := MappedRepo(project, alias); ok {
		t.Fatal("backend alias was eligible for dispatch")
	}
	target := map[string]string{"workspaceRoot": ui, "reason": "Makes the request"}
	reference := map[string]string{"workspaceRoot": alias, "reason": "Declares the endpoint"}
	outside := map[string]string{"workspaceRoot": t.TempDir(), "reason": "Unmapped"}
	got := classifyJSON(t, project, Report{}, withMatches(withTarget(backendJSON, ui), reference, outside, target))
	want := []store.BugMatchedRepo{
		{Name: "panel", WorkspaceRoot: realPath(t, ui), Branch: "feature", RepoRole: config.RepoRoleFullstack, Reason: target["reason"]},
		{Name: "service", WorkspaceRoot: realPath(t, api), Branch: "stable", RepoRole: config.RepoRoleBackend, Reason: reference["reason"]},
	}
	if got.Verdict != store.BoundaryOutOfScopeBackend || got.TargetWorkspaceRoot != want[0].WorkspaceRoot ||
		!slices.Equal(got.MatchedRepos, want) {
		t.Fatalf("wrong verified matches: %+v", got)
	}
	duplicate := map[string]string{"workspaceRoot": api, "reason": "Same repository"}
	got = classifyJSON(t, project, Report{}, withMatches(withTarget(humanJSON, ""), reference, duplicate, outside))
	if got.Verdict != store.BoundaryNeedsHuman || got.TargetWorkspaceRoot != "" || !slices.Equal(got.MatchedRepos, want[1:]) {
		t.Fatalf("ambiguous finding lost its verified reference: %+v", got)
	}
	got = classifyJSON(t, project, Report{}, withMatches(withTarget(frontendJSON, alias), target))
	assertInconclusive(t, got)
	if len(got.MatchedRepos) != 0 || got.TargetWorkspaceRoot != "" {
		t.Fatalf("backend target survived verification: %+v", got)
	}
	got = classifyJSON(t, project, Report{}, withMatches(withTarget(frontendJSON, ui), reference,
		map[string]string{"workspaceRoot": project.WorkspaceRoot, "reason": "Shared route"},
		map[string]string{"workspaceRoot": project.BoundRepos[3].WorkspaceRoot, "reason": "Overflow"}))
	if len(got.MatchedRepos) != 3 || got.MatchedRepos[0].WorkspaceRoot != want[0].WorkspaceRoot ||
		got.MatchedRepos[1] != want[1] || got.MatchedRepos[2].Name != "default" {
		t.Fatalf("target must fit within the three matches: %+v", got)
	}
}

func TestClassifierWithoutEligiblePrimary(t *testing.T) {
	project := testProject(t)
	project.RepoRole = config.RepoRoleBackend
	frontend := testProject(t).WorkspaceRoot
	project.BoundRepos = []config.BoundRepo{
		{WorkspaceRoot: t.TempDir()}, {WorkspaceRoot: frontend, RepoRole: config.RepoRoleFrontend},
	}
	for _, primary := range []string{project.WorkspaceRoot, "", filepath.Join(frontend, "missing")} {
		project.WorkspaceRoot = primary
		got := New(verifyFunc(func(_ context.Context, root string, req VerificationRequest) ([]byte, error) {
			if root != realPath(t, frontend) || len(req.CandidateRepos) != 1 || req.CandidateRepos[0].WorkspaceRoot != root {
				t.Fatalf("unexpected fallback to %q with candidates %+v", root, req.CandidateRepos)
			}
			return []byte(withTarget(frontendJSON, "")), nil
		})).Classify(t.Context(), project, Report{})
		if got.Verdict != store.BoundaryFrontendLocal || got.TargetWorkspaceRoot != realPath(t, frontend) {
			t.Fatalf("single bound candidate = %+v", got)
		}
	}
	assertInconclusive(t, classifyJSON(t, project, Report{}, withTarget(frontendJSON, t.TempDir())))
}

func TestClassifierConfinesEvidenceToSelectedRepo(t *testing.T) {
	project := testProject(t)
	project.StoryWorkspaceRoot = t.TempDir()
	second := testProject(t).WorkspaceRoot
	backend := testProject(t).WorkspaceRoot
	project.BoundRepos = []config.BoundRepo{
		{WorkspaceRoot: second}, {WorkspaceRoot: backend, RepoRole: config.RepoRoleBackend},
	}
	if err := os.Rename(filepath.Join(second, "src/Button.tsx"), filepath.Join(second, "src/Panel.tsx")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(project.WorkspaceRoot, "src/Button.tsx"), filepath.Join(second, "src/Link.tsx")); err != nil {
		t.Fatal(err)
	}
	panel := strings.Replace(frontendJSON, "Button.tsx", "Panel.tsx", 1)
	got := classifyJSON(t, project, Report{}, withTarget(panel, second))
	if got.Verdict != store.BoundaryFrontendLocal || got.TargetWorkspaceRoot != realPath(t, second) {
		t.Fatalf("secondary source not verified: %+v", got)
	}
	got = classifyJSON(t, project, Report{}, withTarget(backendJSON, second))
	if got.Verdict != store.BoundaryOutOfScopeBackend || got.TargetWorkspaceRoot != realPath(t, second) {
		t.Fatalf("secondary API call not verified: %+v", got)
	}
	got = classifyJSON(t, project, Report{}, withTarget(humanJSON, ""))
	if got.Verdict != store.BoundaryNeedsHuman || got.Reason != "The API contract is unavailable" || got.TargetWorkspaceRoot != "" {
		t.Fatalf("lost decision questions for an ambiguous target: %+v", got)
	}
	for name, raw := range map[string]string{
		"omitted": frontendJSON, "empty": withTarget(frontendJSON, ""),
		"story":                      withTarget(frontendJSON, project.StoryWorkspaceRoot),
		"unmapped":                   withTarget(frontendJSON, testProject(t).WorkspaceRoot),
		"relative":                   withTarget(frontendJSON, "."),
		"backend repo":               withTarget(frontendJSON, backend),
		"primary only":               withTarget(frontendJSON, second),
		"secondary only":             withTarget(panel, project.WorkspaceRoot),
		"second citation in primary": withTarget(strings.Replace(panel, `Panel.tsx:2"`, `Panel.tsx:2","file:src/Button.tsx:2"`, 1), second),
		"cross-repo symlink":         withTarget(strings.Replace(panel, "Panel.tsx", "Link.tsx", 1), second),
		"outside ownership":          withTarget(strings.Replace(panel, "src/Panel.tsx", "src-other/Button.tsx", 1), second),
		"API call without repo":      backendJSON,
		"non-API handoff":            withTarget(strings.Replace(backendJSON, "src/api/items.ts", "src/Panel.tsx", 1), second),
	} {
		t.Run(name, func(t *testing.T) {
			got := classifyJSON(t, project, Report{}, raw)
			assertInconclusive(t, got)
			if got.TargetWorkspaceRoot != "" {
				t.Fatalf("unverified target survived: %+v", got)
			}
		})
	}
}

func TestClassifierBackendAndHumanRoutes(t *testing.T) {
	project := testProject(t)
	t.Run("backend handoff", func(t *testing.T) {
		got := classifyJSON(t, project, Report{Logs: []string{"GET /items returned HTTP 502"}}, backendJSON)
		if got.Verdict != store.BoundaryOutOfScopeBackend || got.HandoffDraft == "" ||
			!slices.Equal(got.EvidenceRefs, []string{"file:src/api/items.ts:2"}) {
			t.Fatalf("backend verdict: %+v", got)
		}
	})
	t.Run("uncertain contract", func(t *testing.T) {
		got := classifyJSON(t, project, Report{Description: "Response schema changed"}, humanJSON)
		if got.Verdict != store.BoundaryNeedsHuman || !slices.Equal(got.DecisionQuestions, []string{"Which response schema applies to this request?"}) {
			t.Fatalf("human verdict: %+v", got)
		}
	})
	t.Run("offline with backend signals", func(t *testing.T) {
		got := New(verifyFunc(func(context.Context, string, VerificationRequest) ([]byte, error) {
			return nil, errors.New("codex unavailable")
		})).Classify(t.Context(), project, Report{Logs: []string{"HTTP/2 502"}})
		assertInconclusive(t, got)
		if !strings.Contains(got.Reason, "codex unavailable") {
			t.Fatalf("verification failure was hidden: %+v", got)
		}
	})
	t.Run("backend repo skips verification", func(t *testing.T) {
		project.RepoRole = config.RepoRoleBackend
		got := New(verifyFunc(func(context.Context, string, VerificationRequest) ([]byte, error) {
			t.Fatal("verified an out-of-scope workspace")
			return nil, nil
		})).Classify(t.Context(), project, Report{Description: "CSS broken"})
		assertInconclusive(t, got)
	})
}

func TestClassifierRejectsUnprovenOwnership(t *testing.T) {
	project := testProject(t)
	other := testProject(t)
	if err := os.Symlink(filepath.Join(other.WorkspaceRoot, "src/Button.tsx"), filepath.Join(project.WorkspaceRoot, "src/External.tsx")); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{
		"file:src-other/Button.tsx:2", "file:src/missing.ts:1", "file:src/Button.tsx:42",
		"file:src/Button.tsx:0", "file:src/External.tsx:2", "file:src/../src-other/Button.tsx:2",
		"file:" + filepath.Join(project.WorkspaceRoot, "src/Button.tsx") + ":2",
	} {
		t.Run(ref, func(t *testing.T) {
			got := classifyJSON(t, project, Report{}, strings.Replace(frontendJSON, "file:src/Button.tsx:2", ref, 1))
			assertInconclusive(t, got)
		})
	}
	t.Run("unexplained backend response", func(t *testing.T) {
		assertInconclusive(t, classifyJSON(t, project, Report{Logs: []string{`{"status":502}`}}, frontendJSON))
	})
	t.Run("backend without a client-side call", func(t *testing.T) {
		assertInconclusive(t, classifyJSON(t, project, Report{}, strings.Replace(backendJSON, "src/api/items.ts", "src/Button.tsx", 1)))
	})
}

func TestClassifierEmptyPathsAllowOnlyVerifiedWorkspaceFiles(t *testing.T) {
	project := testProject(t)
	second := testProject(t).WorkspaceRoot
	project.BoundRepos = []config.BoundRepo{{WorkspaceRoot: second}}
	if err := os.Symlink(filepath.Join(project.WorkspaceRoot, "src/Button.tsx"), filepath.Join(second, "link.tsx")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw, source string
		verdict     store.BoundaryVerdict
	}{
		{frontendJSON, "src/Button.tsx", store.BoundaryFrontendLocal},
		{backendJSON, "src/api/items.ts", store.BoundaryOutOfScopeBackend},
	} {
		t.Run(string(tc.verdict), func(t *testing.T) {
			p := project
			check := func(path string) Result {
				raw := strings.Replace(tc.raw, tc.source, path, 1)
				return classifyJSON(t, p, Report{}, withTarget(raw, second))
			}
			assertInconclusive(t, check("src-other/Button.tsx"))
			for _, empty := range [][]string{nil, {}} {
				if tc.verdict == store.BoundaryFrontendLocal {
					p.OwnedPaths = empty
				} else {
					p.APIClientPaths = empty
				}
				if got := check("src-other/Button.tsx"); got.Verdict != tc.verdict || got.TargetWorkspaceRoot != realPath(t, second) {
					t.Fatalf("empty paths rejected verified source: %+v", got)
				}
				for _, path := range []string{"link.tsx", "src/../src/Button.tsx", "src", "missing.tsx"} {
					assertInconclusive(t, check(path))
				}
			}
		})
	}
}

func TestClassifierRejectsMalformedOrAmbiguousVerification(t *testing.T) {
	project := testProject(t)
	cases := map[string]string{
		"trailing data":               frontendJSON + `{}`,
		"unknown field":               strings.Replace(frontendJSON, `"reason":`, `"unexpected":true,"reason":`, 1),
		"duplicate field":             strings.Replace(frontendJSON, `"reason":`, `"verdict":"needs_human","reason":`, 1),
		"duplicate target":            withTarget(withTarget(frontendJSON, ""), project.WorkspaceRoot),
		"null target":                 strings.Replace(frontendJSON, `"reason":`, `"targetWorkspaceRoot":null,"reason":`, 1),
		"wrong target type":           strings.Replace(frontendJSON, `"reason":`, `"targetWorkspaceRoot":42,"reason":`, 1),
		"null matched repos":          strings.Replace(frontendJSON, `"reason":`, `"matchedRepos":null,"reason":`, 1),
		"wrong match type":            strings.Replace(frontendJSON, `"reason":`, `"matchedRepos":["untrusted"],"reason":`, 1),
		"missing field":               strings.Replace(frontendJSON, `"handoffDraft":"",`, "", 1),
		"null field":                  strings.Replace(frontendJSON, `"handoffDraft":""`, `"handoffDraft":null`, 1),
		"wrong field name":            strings.Replace(frontendJSON, "evidenceRefs", "EvidenceRefs", 1),
		"wrong field type":            strings.Replace(frontendJSON, `"decisionQuestions":[]`, `"decisionQuestions":""`, 1),
		"unknown verdict":             strings.Replace(frontendJSON, "frontend_local", "unknown", 1),
		"unknown contract":            strings.Replace(frontendJSON, "not_involved", "uncertain", 1),
		"backend without a draft":     strings.Replace(backendJSON, "Inspect the items RPC behind GET /items and compare the failing response", "", 1),
		"backend contract unverified": strings.Replace(backendJSON, "frontend_complies", "uncertain", 1),
		"human without questions":     strings.Replace(humanJSON, `["Which response schema applies to this request?"]`, "[]", 1),
		"too many questions":          strings.Replace(humanJSON, `["Which response schema applies to this request?"]`, `["a?","b?","c?","d?"]`, 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			assertInconclusive(t, classifyJSON(t, project, Report{}, raw))
		})
	}
}

func TestExtractSignals(t *testing.T) {
	report := Report{
		Title:          "CSS layout overlaps the header",
		Description:    "TypeError in form validation",
		AttachmentText: []string{"The frontend sent the wrong request parameter.", "response is missing field status"},
		Logs:           []string{"HTTP/1.1 502 Bad Gateway", "java.lang.NullPointerException", "database timeout and RPC error"},
	}
	got := ExtractSignals(report)
	if len(got.Backend) != 4 || len(got.Frontend) != 4 {
		t.Fatalf("signals: %+v", got)
	}
	for _, text := range []string{"HTTP 403", "HTTP 5xx", "Traceback (most recent call last)", "goroutine 1 [running]", "SQLSTATE 42P01"} {
		if got := ExtractSignals(Report{Description: text}); len(got.Backend) != 1 {
			t.Errorf("backend signal for %q: %+v", text, got)
		}
	}
	if got := ExtractSignals(Report{Description: "Thanks for the update, item 500 was reviewed."}); len(got.Backend)+len(got.Frontend) != 0 {
		t.Fatalf("chatter matched deterministic signals: %+v", got)
	}
}

type runFunc func(context.Context, string, ...string) ([]byte, []byte, error)

func (f runFunc) Run(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
	return f(ctx, binary, args...)
}

func TestCodexVerifierUsesReadOnlySchemaAndFinalMessage(t *testing.T) {
	project := testProject(t)
	verifier := NewCodexVerifier("codex-test", runFunc(func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
		if bin != "codex-test" || !slices.Equal(args[:7], []string{"--ask-for-approval", "never", "exec", "--sandbox", "read-only", "--cd", project.WorkspaceRoot}) {
			t.Fatalf("Codex command: %s %v", bin, args)
		}
		schemaPath := args[slices.Index(args, "--output-schema")+1]
		schema, err := os.ReadFile(schemaPath)
		if err != nil {
			t.Fatal(err)
		}
		var fields struct {
			AdditionalProperties bool     `json:"additionalProperties"`
			Required             []string `json:"required"`
			Properties           map[string]struct {
				Type     string
				MaxItems int
				Items    struct {
					Required             []string
					AdditionalProperties bool
				}
			} `json:"properties"`
		}
		if err := json.Unmarshal(schema, &fields); err != nil || fields.AdditionalProperties || len(fields.Required) != 11 ||
			!slices.Contains(fields.Required, "targetWorkspaceRoot") || fields.Properties["targetWorkspaceRoot"].Type != "string" {
			t.Fatalf("output schema: %s (%v)", schema, err)
		}
		matches := fields.Properties["matchedRepos"]
		if !slices.Contains(fields.Required, "matchedRepos") || matches.Type != "array" || matches.MaxItems != 3 ||
			matches.Items.AdditionalProperties || !slices.Equal(matches.Items.Required, []string{"workspaceRoot", "reason"}) {
			t.Fatalf("matchedRepos schema: %s", schema)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("Codex process has no deadline")
		}
		if !strings.Contains(args[len(args)-1], `"description":"Layout broken"`) {
			t.Fatalf("report missing from verification prompt: %s", args[len(args)-1])
		}
		outPath := args[slices.Index(args, "--output-last-message")+1]
		return []byte("streamed progress, not the JSON result"), nil, os.WriteFile(outPath, []byte(frontendJSON), 0o600)
	}))
	raw, err := verifier.Verify(t.Context(), project.WorkspaceRoot, VerificationRequest{Report: Report{Description: "Layout broken"}})
	if err != nil || string(raw) != frontendJSON {
		t.Fatalf("verification = %q, %v", raw, err)
	}
}

func TestCodexVerifierPassesCandidateDirectoriesAndImageFiles(t *testing.T) {
	project := testProject(t)
	primary := realPath(t, project.WorkspaceRoot)
	secondary := realPath(t, testProject(t).WorkspaceRoot)
	backend := realPath(t, t.TempDir())
	project.BoundRepos = []config.BoundRepo{
		{Name: "mobile", WorkspaceRoot: secondary, Branch: "release/mobile"},
		{WorkspaceRoot: secondary}, {WorkspaceRoot: backend, RepoRole: config.RepoRoleBackend},
	}
	dir := t.TempDir()
	one, two := filepath.Join(dir, "one shot.png"), filepath.Join(dir, "two.jpg")
	for _, path := range []string{one, two} {
		if err := os.WriteFile(path, []byte("example"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(project.WorkspaceRoot)
	relative, err := filepath.Rel(project.WorkspaceRoot, two)
	if err != nil {
		t.Fatal(err)
	}
	report := Report{
		Title: "[mobile] Missing selection", Description: "See ![shot](data:image/png;base64,c2hvdA==)",
		ExtraContext: "Pasted data:image/png;charset=utf-8;base64,YWJj\neHl6",
		ImagePaths:   []string{one, filepath.Join(dir, "missing.png"), dir, relative},
	}
	story := t.TempDir()
	for _, tc := range []struct {
		name, storyRoot, cd string
		addDirs             []string
	}{
		{"story", story, story, []string{secondary, primary, backend}},
		{"fallback", "", secondary, []string{primary, backend}},
		{"same as repo", project.WorkspaceRoot, project.WorkspaceRoot, []string{secondary, backend}},
		{"relative working directory", ".", ".", []string{secondary, backend}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project.StoryWorkspaceRoot = tc.storyRoot
			verifier := NewCodexVerifier("", runFunc(func(_ context.Context, bin string, args ...string) ([]byte, []byte, error) {
				if bin != "codex" || !slices.Equal(args[:7], []string{"--ask-for-approval", "never", "exec", "--sandbox", "read-only", "--cd", tc.cd}) {
					t.Fatalf("unexpected command: %s %q", bin, args)
				}
				var dirs, images []string
				for i, arg := range args {
					switch arg {
					case "--add-dir":
						dirs = append(dirs, args[i+1])
					case "-i":
						images = append(images, args[i+1])
					}
				}
				if !slices.Equal(dirs, tc.addDirs) || len(images) != 2 || images[0] != one ||
					!filepath.IsAbs(images[1]) || realPath(t, images[1]) != realPath(t, two) ||
					slices.Contains(args, "--skip-git-repo-check") != (tc.cd == story) || args[len(args)-2] != "--" {
					t.Fatalf("unexpected repository or image flags: %q", args)
				}
				prompt := args[len(args)-1]
				for _, want := range []string{"STORY_REPOS.md", "module prefix", "targetWorkspaceRoot", `"candidateRepos"`, secondary, "release/mobile", report.Title,
					"1-3 repositories", "matchedRepos", `"referenceRepos"`, backend, "read-only", "API contract"} {
					if !strings.Contains(prompt, want) {
						t.Fatalf("prompt missing %q: %s", want, prompt)
					}
				}
				for _, unwanted := range []string{"base64", "ZXhhbXBsZQ==", "c2hvdA==", "YWJj", "eHl6", "imagePaths", dir} {
					if strings.Contains(prompt, unwanted) {
						t.Fatalf("image data or paths leaked into the prompt: %q", unwanted)
					}
				}
				out := args[slices.Index(args, "--output-last-message")+1]
				raw := withMatches(withTarget(frontendJSON, secondary),
					map[string]string{"workspaceRoot": secondary, "reason": "Renders the panel"},
					map[string]string{"workspaceRoot": backend, "reason": "Defines the selection contract"})
				return nil, nil, os.WriteFile(out, []byte(raw), 0o600)
			}))
			got := New(verifier).Classify(t.Context(), project, report)
			if got.Verdict != store.BoundaryFrontendLocal || got.TargetWorkspaceRoot != secondary ||
				len(got.MatchedRepos) != 2 || got.MatchedRepos[1].WorkspaceRoot != backend || got.MatchedRepos[1].RepoRole != config.RepoRoleBackend {
				t.Fatalf("verified result: %+v", got)
			}
		})
	}
}

func classifyJSON(t *testing.T, project config.BugProjectConfig, report Report, raw string) Result {
	t.Helper()
	return New(verifyFunc(func(context.Context, string, VerificationRequest) ([]byte, error) {
		return []byte(raw), nil
	})).Classify(t.Context(), project, report)
}

func assertInconclusive(t *testing.T, result Result) {
	t.Helper()
	if result.Verdict != store.BoundaryNeedsHuman || len(result.DecisionQuestions) < 1 || len(result.DecisionQuestions) > 3 ||
		len(result.EvidenceRefs) != 0 || result.HandoffDraft != "" {
		t.Fatalf("expected conservative needs_human verdict, got %+v", result)
	}
}
