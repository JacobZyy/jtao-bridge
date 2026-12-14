package bug

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/config"
)

var (
	unsafeWorkspaceID = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	manifestLine      = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")
)

// EnsureStoryWorkspace maintains a plain directory describing the repositories
// for a story. Projects without a story need at least two local repositories.
func EnsureStoryWorkspace(baseDir string, project config.ProjectMapping) (string, error) {
	prefix, id := "story-", project.MeegleStoryID
	if id == "" {
		local := 0
		for _, repo := range project.BoundRepos {
			if repo.WorkspaceRoot != "" {
				local++
			}
		}
		if local < 2 {
			return "", nil
		}
		prefix, id = "project-", project.ID
	}

	stories := filepath.Join(baseDir, "stories")
	root := filepath.Join(stories, prefix+unsafeWorkspaceID.ReplaceAllString(id, "_"))
	if err := ensurePlainDirs(stories, root); err != nil {
		return "", err
	}
	if _, err := os.Lstat(filepath.Join(root, ".git")); err == nil {
		return "", fmt.Errorf("story workspace %q is a Git repository", root)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := writeStoryManifest(root, storyManifest(project)); err != nil {
		return "", err
	}
	return root, nil
}

func ensurePlainDirs(dirs ...string) error {
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		// MkdirAll also succeeds for a symlink to a directory.
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("expected a plain directory at %q", dir)
		}
	}
	return nil
}

func storyManifest(project config.ProjectMapping) []byte {
	var doc bytes.Buffer
	line := manifestLine.Replace
	fmt.Fprintf(&doc, "# %s\n\n", line(cmp.Or(project.MeegleStoryName, project.Name)))
	fmt.Fprintf(&doc, "- Meegle story ID: %s\n- Meegle story URL: %s\n- Meegle project key: %s\n\n",
		line(project.MeegleStoryID), line(project.MeegleStoryURL), line(project.MeegleProjectKey))
	doc.WriteString("## Repositories\n\n")
	doc.WriteString("| name | repoRole | branch | workspaceRoot | state |\n| --- | --- | --- | --- | --- |\n")
	cell := func(value string) string {
		return strings.ReplaceAll(line(value), "|", `\|`)
	}
	for _, repo := range project.BoundRepos {
		fmt.Fprintf(&doc, "| %s | %s | %s | %s | %s |\n",
			cell(repo.Name), cell(string(repo.RepoRole)), cell(repo.Branch),
			cell(cmp.Or(repo.WorkspaceRoot, "(not cloned locally)")), cell(repo.State))
	}
	return doc.Bytes()
}

func writeStoryManifest(root string, data []byte) error {
	path := filepath.Join(root, "STORY_REPOS.md")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("expected a regular file at %q", path)
		}
		current, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Equal(current, data) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Snapshot readers and the CLI may access the manifest concurrently.
	file, err := os.CreateTemp(root, ".STORY_REPOS-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
