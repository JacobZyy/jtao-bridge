package server

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

func readFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var frame strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		frame.WriteString(line)
		if line == "\n" {
			return frame.String()
		}
	}
}

func readSnapshot(t *testing.T, reader *bufio.Reader) BugOverviewSnapshot {
	t.Helper()
	frame := readFrame(t, reader)
	for frame == ": keepalive\n\n" {
		frame = readFrame(t, reader)
	}
	data, ok := strings.CutPrefix(frame, "event: snapshot\ndata: ")
	if !ok {
		t.Fatalf("unexpected event %q", frame)
	}
	var snapshot BugOverviewSnapshot
	if err := json.Unmarshal([]byte(data), &snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestEventsSendInitialSnapshotKeepaliveAndChanges(t *testing.T) {
	b := bridgeFixture(t)
	addCard(t, b, store.BugCard{ID: "bug1"})
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.events(w, r, 20*time.Millisecond)
	}))
	defer listener.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(listener.URL + "/api/bugs/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream headers = %s %v", resp.Status, resp.Header)
	}
	reader := bufio.NewReader(resp.Body)
	initial := readSnapshot(t, reader)
	if initial.Counts.Triaging != 1 || len(initial.Cards) != 1 {
		t.Fatalf("initial snapshot = %+v", initial)
	}
	if got := readFrame(t, reader); got != ": keepalive\n\n" {
		t.Fatalf("keepalive = %q", got)
	}
	post(t, b, "/api/bugs/move", `{"bugId":"bug1","targetColumn":"pending_verify"}`, http.StatusOK)
	updated := readSnapshot(t, reader)
	if updated.Counts.PendingVerify != 1 || updated.Cards[0].ColumnStatus != store.ColumnPendingVerify {
		t.Fatalf("changed snapshot = %+v", updated)
	}
	otherProcess, err := store.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer otherProcess.Close()
	if err := otherProcess.CreateBugCard(t.Context(), store.BugCard{ID: "bug2", SourceType: store.SourceManual, Title: "Another bug"}); err != nil {
		t.Fatal(err)
	}
	if next := readSnapshot(t, reader); next.Counts.Total != 2 || next.Counts.Triaging != 1 {
		t.Fatalf("snapshot after external write = %+v", next)
	}
}

func TestEventsReloadExternalConfig(t *testing.T) {
	b := bridgeFixture(t)
	cfg := b.currentConfig()
	cfg.Projects = slices.Clone(cfg.Projects)
	cfg.Projects[0].Name = "In memory"
	b.config.Store(&cfg)
	b.reloadExternalConfig()
	if b.currentConfig().Projects[0].Name != "In memory" {
		t.Fatal("unchanged file overwrote in-memory config")
	}
	listener := httptest.NewServer(b.Handler())
	defer listener.Close()
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(listener.URL + "/api/bugs/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if readSnapshot(t, reader).Projects[0].Archived {
		t.Fatal("unexpected initial archive")
	}
	external, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	external.Projects[0].Archived = true
	if err := config.Save(external); err != nil {
		t.Fatal(err)
	}
	if got := readSnapshot(t, reader).Projects[0]; !got.Archived || got.Name != "Frontend" {
		t.Fatalf("external config snapshot = %+v", got)
	}
}

type listeningLine chan string

func (line listeningLine) Write(data []byte) (int, error) {
	line <- string(data)
	return len(data), nil
}

func TestServePrintsBoundLoopbackURL(t *testing.T) {
	b := bridgeFixture(t)
	line := make(listeningLine, 1)
	if err := b.Serve("0.0.0.0:0", line); err == nil {
		t.Fatal("non-loopback listener was accepted")
	}
	finished := make(chan error, 1)
	go func() { finished <- b.Serve("127.0.0.1:0", line) }()
	defer func() {
		b.cancel()
		select {
		case err := <-finished:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("HTTP server did not stop")
		}
	}()
	var output string
	select {
	case output = <-line:
	case <-time.After(5 * time.Second):
		t.Fatal("no listening line")
	}
	matches := regexp.MustCompile(`^jtao-bridge listening on (http://127\.0\.0\.1:[1-9][0-9]*)\n$`).FindStringSubmatch(output)
	if len(matches) != 2 {
		t.Fatalf("listening line = %q", output)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(matches[1] + "/api/bugs/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if snapshot := readSnapshot(t, bufio.NewReader(resp.Body)); snapshot.Counts.Total != 0 ||
		snapshot.Health.Meegle.PollIntervalMinutes != 20 || snapshot.Health.Meegle.NextPollAt == "" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	req, err := http.NewRequest(http.MethodGet, matches[1]+"/api/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	denied, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer denied.Body.Close()
	if denied.StatusCode != http.StatusForbidden {
		t.Fatalf("unexpected Host got status %s", denied.Status)
	}
}
