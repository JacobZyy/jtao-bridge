package bug

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/JacobZyy/jtao-bridge/internal/store"
)

type downloadFunc func(projectKey, workItemID, fileURL, destPath string) error

func (f downloadFunc) DownloadAttachment(_ context.Context, projectKey, workItemID, fileURL, destPath string) error {
	return f(projectKey, workItemID, fileURL, destPath)
}

func TestDownloadTriageImagesLimitAndCache(t *testing.T) {
	base := t.TempDir()
	card := store.BugCard{ID: "../Bug-1_a/..", MeegleProjectKey: "proj", MeegleWorkItemID: "42"}
	urls := []string{
		"https://img.example.org/a.JPG?size=2&v=3", "https://img.example.org/b.webp#shot",
		"https://img.example.org/c?name=file.jpg", "https://img.example.org/d.gif",
		"https://img.example.org/extra.png",
	}
	dir := filepath.Join(base, "triage-images", "___Bug-1_a___")
	want := []string{
		filepath.Join(dir, "img-0.jpg"), filepath.Join(dir, "img-1.webp"),
		filepath.Join(dir, "img-2.png"), filepath.Join(dir, "img-3.gif"),
	}
	var calls []string
	client := downloadFunc(func(project, item, raw, dest string) error {
		if project != "proj" || item != "42" {
			t.Fatalf("unexpected work item %q/%q", project, item)
		}
		calls = append(calls, raw)
		return os.WriteFile(dest, []byte(raw), 0o600)
	})
	for range 2 {
		got := DownloadTriageImages(t.Context(), client, base, card, urls)
		if !slices.Equal(got, want) || !slices.Equal(calls, urls[:4]) {
			t.Fatalf("paths = %q, downloads = %q", got, calls)
		}
		for i, name := range got {
			if data, err := os.ReadFile(name); err != nil || string(data) != urls[i] {
				t.Fatalf("image %d = %q, %v", i, data, err)
			}
		}
	}
}

func TestDownloadTriageImagesSizeLimits(t *testing.T) {
	const limit = 10 << 20
	base := t.TempDir()
	card := store.BugCard{ID: "bug", MeegleProjectKey: "proj", MeegleWorkItemID: "42"}
	dir := filepath.Join(base, "triage-images", card.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSize := func(name string, size int64) {
		t.Helper()
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(name, size); err != nil {
			t.Fatal(err)
		}
	}
	cached := filepath.Join(dir, "img-0.png")
	empty := filepath.Join(dir, "img-1.png")
	oversized := filepath.Join(dir, "img-2.png")
	writeSize(cached, limit)
	writeSize(empty, 0)
	writeSize(oversized, limit+1)

	urls := []string{"https://img.test/a", "https://img.test/b", "https://img.test/c", "https://img.test/d"}
	var calls []string
	client := downloadFunc(func(_, _, raw, dest string) error {
		calls = append(calls, raw)
		switch raw {
		case urls[1]:
			writeSize(dest, limit)
		case urls[2]:
			writeSize(dest, limit+1)
		case urls[3]:
			writeSize(dest, 0)
		}
		return nil
	})
	got := DownloadTriageImages(t.Context(), client, base, card, urls)
	if !slices.Equal(got, []string{cached, empty}) || !slices.Equal(calls, urls[1:]) {
		t.Fatalf("paths = %q, downloads = %q", got, calls)
	}
	for _, name := range got {
		if info, err := os.Stat(name); err != nil || info.Size() != limit {
			t.Fatalf("expected 10 MiB at %q, got %v, %v", name, info, err)
		}
	}
	assertCachedImages(t, dir, "img-0.png", "img-1.png")
}

func TestDownloadTriageImagesChangedSources(t *testing.T) {
	base := t.TempDir()
	card := store.BugCard{ID: "bug", MeegleProjectKey: "proj", MeegleWorkItemID: "42"}
	urls := []string{"https://img.test/a.png", "https://img.test/b.png", "https://img.test/c.png", "https://img.test/d.png"}
	var calls []string
	client := downloadFunc(func(_, _, raw, dest string) error {
		calls = append(calls, raw)
		return os.WriteFile(dest, []byte(raw), 0o600)
	})
	if got := DownloadTriageImages(t.Context(), client, base, card, urls); len(got) != 4 {
		t.Fatalf("initial paths = %q", got)
	}
	calls = nil
	urls[0], urls[1] = "https://img.test/replaced.png", "https://img.test/updated.jpg"
	got := DownloadTriageImages(t.Context(), client, base, card, urls)
	if len(got) != 4 || !slices.Equal(calls, urls[:2]) {
		t.Fatalf("updated paths = %q, downloads = %q", got, calls)
	}
	assertCachedImages(t, filepath.Join(base, "triage-images", card.ID), "img-0.png", "img-1.jpg", "img-2.png", "img-3.png")
}

func assertCachedImages(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		if entry.Name() != ".sources.json" {
			got = append(got, entry.Name())
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("cache contains %q, want %q", got, want)
	}
}

func TestDownloadTriageImagesBestEffort(t *testing.T) {
	base := t.TempDir()
	card := store.BugCard{ID: "bug", MeegleProjectKey: "proj", MeegleWorkItemID: "42"}
	urls := []string{"https://img.test/partial", "https://img.test/missing", "https://img.test/ok",
		"https://img.test/failed", "https://img.test/extra"}
	var calls []string
	client := downloadFunc(func(_, _, raw, dest string) error {
		calls = append(calls, raw)
		switch raw {
		case urls[0]:
			if err := os.WriteFile(dest, []byte("partial"), 0o600); err != nil {
				t.Fatal(err)
			}
		case urls[1]:
			return nil // CLI exited successfully but left no file.
		case urls[2]:
			return os.WriteFile(dest, []byte("complete"), 0o600)
		}
		return errors.New("download failed")
	})
	got := DownloadTriageImages(t.Context(), client, base, card, urls)
	dir := filepath.Join(base, "triage-images", card.ID)
	if !slices.Equal(got, []string{filepath.Join(dir, "img-2.png")}) || !slices.Equal(calls, urls[:4]) {
		t.Fatalf("paths = %q, downloads = %q", got, calls)
	}
	assertCachedImages(t, dir, "img-2.png")

	if got := DownloadTriageImages(t.Context(), client, base, card, urls[:2]); len(got) != 0 {
		t.Fatalf("all downloads failed, got paths %q", got)
	}
	assertCachedImages(t, dir)
}

func TestDownloadTriageImagesRejectsSymlinks(t *testing.T) {
	card := store.BugCard{ID: "bug", MeegleProjectKey: "proj", MeegleWorkItemID: "42"}
	for _, name := range []string{"triage-images", "triage-images/bug", "triage-images/bug/img-0.png", "triage-images/bug/.sources.json"} {
		t.Run(name, func(t *testing.T) {
			client := downloadFunc(func(_, _, _, _ string) error {
				t.Fatal("download attempted through a symlink")
				return nil
			})
			base, target := t.TempDir(), t.TempDir()
			link := filepath.Join(base, name)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if filepath.Ext(link) == ".png" {
				target = filepath.Join(target, "external.png")
				if err := os.WriteFile(target, []byte("external"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if got := DownloadTriageImages(t.Context(), client, base, card, []string{"https://img.test/a"}); len(got) != 0 {
				t.Fatalf("unsafe paths = %q", got)
			}
		})
	}
}
