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
		if got.Verdict != store.BoundaryFrontendLocal || !slices.Equal(got.EvidenceRefs, []string{"file:src/Button.tsx:2"}) {
			t.Fatalf("frontend verdict: %+v", got)
		}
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
	t.Run("empty ownership manifest", func(t *testing.T) {
		project.OwnedPaths = nil
		assertInconclusive(t, classifyJSON(t, project, Report{}, frontendJSON))
	})
}

func TestClassifierRejectsMalformedOrAmbiguousVerification(t *testing.T) {
	project := testProject(t)
	cases := map[string]string{
		"trailing data":               frontendJSON + `{}`,
		"unknown field":               strings.Replace(frontendJSON, `"reason":`, `"unexpected":true,"reason":`, 1),
		"duplicate field":             strings.Replace(frontendJSON, `"reason":`, `"verdict":"needs_human","reason":`, 1),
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
		}
		if err := json.Unmarshal(schema, &fields); err != nil || fields.AdditionalProperties || len(fields.Required) != 7 {
			t.Fatalf("output schema: %s (%v)", schema, err)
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
