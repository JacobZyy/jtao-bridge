package server

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/bug"
	"github.com/JacobZyy/jtao-bridge/internal/channel/meegle"
)

func pollClient(query func(context.Context)) *meegle.Client {
	return meegle.New("", testRunner(func(ctx context.Context, _ string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args[:2], " ") {
		case "auth status":
			return []byte(`{"authenticated":true}`), nil, nil
		case "workitem query":
			query(ctx)
			return []byte(`{"data":{"list":[]}}`), nil, nil
		default:
			return nil, nil, fmt.Errorf("unexpected command %q", args)
		}
	}))
}

func checkDeadline(t *testing.T, health MeegleHealth, start time.Time, minutes int) time.Time {
	t.Helper()
	next, err := time.Parse(time.RFC3339, health.NextPollAt)
	window := time.Duration(minutes) * time.Minute
	if err != nil || health.PollIntervalMinutes != minutes || next.Before(start.Add(window)) || next.After(time.Now().Add(window)) {
		t.Fatalf("expected a fresh %dm window since %s, got %+v (%v)", minutes, start, health, err)
	}
	return next
}

func TestManualSyncResetsPollerAndPublishesDeadlineToSSE(t *testing.T) {
	b := bridgeFixture(t)
	b.meegle = pollClient(func(context.Context) {})
	start := time.Now()
	b.StartPoller()
	initial := checkDeadline(t, b.Health(t.Context()).Meegle, start, 20)
	b.StartPoller()
	listener := httptest.NewServer(b.Handler())
	defer listener.Close()
	client := http.Client{Timeout: 5 * time.Second}
	stream, err := client.Get(listener.URL + "/api/bugs/events")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	reader := bufio.NewReader(stream.Body)
	if got := readSnapshot(t, reader).Health.Meegle.NextPollAt; got != initial.Format(time.RFC3339Nano) {
		t.Fatalf("duplicate StartPoller changed the initial schedule to %q", got)
	}
	changed := b.changes()
	start = time.Now()
	result := responseAs[SyncResult](t, post(t, b, "/api/bugs/sync", "", http.StatusOK))
	health := result.Snapshot.Health.Meegle
	if next := checkDeadline(t, health, start, 20); !next.After(initial) || health.LastSyncAt == "" {
		t.Fatalf("manual sync did not advance the deadline: %+v", health)
	}
	select {
	case <-changed:
	default:
		t.Fatal("manual sync did not notify listeners")
	}
	// An active stream may see both the initial reset and the completed sync.
	for readSnapshot(t, reader).Health.Meegle.NextPollAt != health.NextPollAt {
	}
	start = time.Now()
	post(t, b, "/api/bugs/config", `{"meeglePollIntervalMinutes":3}`, http.StatusOK)
	checkDeadline(t, readSnapshot(t, reader).Health.Meegle, start, 3)
	post(t, b, "/api/bugs/config", `{"meeglePollIntervalMinutes":0}`, http.StatusOK)
	if disabled := readSnapshot(t, reader).Health.Meegle; disabled.PollIntervalMinutes != 0 || disabled.NextPollAt != "" {
		t.Fatalf("disabled schedule = %+v", disabled)
	}
	w := post(t, b, "/api/bugs/sync", "", http.StatusOK)
	if strings.Contains(w.Body.String(), "nextPollAt") {
		t.Fatalf("manual sync rearmed a disabled poller: %s", w.Body)
	}
}

func TestPollerDefaultsAndOwnerSync(t *testing.T) {
	b := bridgeFixture(t)
	b.meegle = pollClient(func(context.Context) {})
	b.StartPoller()
	const route = "/api/bugs/config"
	config := responseAs[map[string]any](t, request(t, b, http.MethodGet, route, "", http.StatusOK))
	if config["meeglePollIntervalMinutes"] != float64(20) || config["onlyAssignedToMe"] != true || config["groupChatMuted"] != true {
		t.Fatalf("missing wire defaults: %v", config)
	}
	before := b.Health(t.Context()).Meegle.NextPollAt
	post(t, b, route, `{"groupChatMuted":false,"onlyAssignedToMe":false,"projects":[{"id":"web","name":"Web",
		"enabled":true,"meegleProjectKey":"web","repoRole":"frontend","deliveryMode":"local_only","feishuChatIds":["oc_team"]}]}`, http.StatusOK)
	post(t, b, route, `{"meeglePollIntervalMinutes":-1}`, http.StatusBadRequest)
	if next := b.Health(t.Context()).Meegle.NextPollAt; before != next {
		t.Fatalf("unrelated or rejected patch reset the timer: %s -> %s", before, next)
	}
	start := time.Now()
	if msg := b.ownerCommandMessage(t.Context(), nil, "oc_team", "sync", ""); !strings.Contains(msg, "Sync processed") {
		t.Fatalf("owner sync = %s", msg)
	}
	checkDeadline(t, b.Health(t.Context()).Meegle, start, 20)
}

func TestScheduledPollAndManualSyncSerialize(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate_bridge_%t", separate), func(t *testing.T) {
			b := bridgeFixture(t)
			manual := b
			if separate {
				other, err := Open(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				manual = other
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			started := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			b.meegle = pollClient(func(queryCtx context.Context) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-release:
					case <-queryCtx.Done():
					case <-ctx.Done():
					}
				}
			})
			manual.meegle = b.meegle
			timers := make(chan chan time.Time, 4)
			b.startPoller(func(time.Duration) <-chan time.Time {
				tick := make(chan time.Time)
				timers <- tick
				return tick
			})
			close(<-timers)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("scheduled sync did not start")
			}
			changed := manual.changes()
			done := make(chan error, 1)
			start := time.Now()
			go func() {
				_, err := manual.Sync(ctx, bug.SyncRequest{})
				done <- err
			}()
			select {
			case <-changed:
			case <-ctx.Done():
				t.Fatal("manual sync did not reset the timer while waiting")
			}
			checkDeadline(t, manual.Health(ctx).Meegle, start, 20)
			select {
			case err := <-done:
				t.Fatalf("manual sync overlapped scheduled poll: %v", err)
			case <-time.After(150 * time.Millisecond):
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("concurrent Meegle queries: %d", got)
			}
			start = time.Now()
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("manual sync did not finish after scheduled poll")
			}
			if calls.Load() != 2 {
				t.Fatalf("Meegle sync count = %d", calls.Load())
			}
			// A CLI or MCP instance has its own Bridge but shares the sync audit.
			next := checkDeadline(t, b.Health(ctx).Meegle, start, 20)
			if separate {
				last, err := b.db.LatestAuditLog(ctx, bug.SyncAuditAction)
				if err != nil || next.Before(last.CreatedAt.Add(20*time.Minute)) {
					t.Fatalf("did not adopt external sync time: %s vs %+v, %v", next, last, err)
				}
			}
		})
	}
}

func TestExternalManualSyncSignalsBeforeQueryCompletes(t *testing.T) {
	b := bridgeFixture(t)
	b.StartPoller()
	other, err := Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := make(chan struct{})
	other.meegle = pollClient(func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	changed := b.changes()
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := other.Sync(ctx, bug.SyncRequest{})
		done <- err
	}()
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("external manual sync did not notify the running poller")
	}
	health := b.Health(ctx).Meegle
	if health.LastSyncAt != "" {
		t.Fatalf("expected a reset before sync completion: %+v", health)
	}
	checkDeadline(t, health, start, 20)
	changed = b.changes()
	start = time.Now()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("external sync completion did not notify the running poller")
	}
	checkDeadline(t, b.Health(ctx).Meegle, start, 20)
}

func TestPollerShutdownCancelsInFlightSync(t *testing.T) {
	b := bridgeFixture(t)
	started := make(chan struct{})
	b.meegle = pollClient(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	})
	b.startPoller(func(time.Duration) <-chan time.Time {
		tick := make(chan time.Time)
		close(tick)
		return tick
	})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("poll did not start")
	}
	done := make(chan error, 1)
	go func() { done <- b.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not cancel and join the poller")
	}
}
