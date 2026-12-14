package meegle

import (
	"html"
	"regexp"
	"strings"
)

// Match mixed Markdown and HTML in source order.
var bugImagePattern = regexp.MustCompile(
	`(?i)!\[[^\]\n]*\]\(\s*<?(https?://(?:[^\s()<>]|\([^\s()]*\))+)>?(?:\s+"[^"]*"|\s+'[^']*')?\s*\)` +
		`|<img\b[^>]*?\s+src\s*=\s*["'](https?://[^\s"'<>]+)["'][^>]*>`)

var descriptionComment = regexp.MustCompile(`(?s)<!--.*?-->`)
var descriptionBreak = regexp.MustCompile(`(?i)<(?:br\s*/?|/?p)>`)

func richText(value any) string {
	if obj, ok := value.(map[string]any); ok {
		return firstText(obj, "markdown", "text", "content", "string_value")
	}
	return scalarText(value)
}

type ParsedDescription struct {
	Text      string
	ImageURLs []string
}

func ParseDescription(description string) ParsedDescription {
	text, images := SplitDescription(description)
	return ParsedDescription{Text: text, ImageURLs: images}
}

// SplitDescription separates screenshots and drops embedded attachment and mention metadata.
func SplitDescription(description string) (string, []string) {
	urls := []string{}
	seen := make(map[string]bool)
	description = descriptionComment.ReplaceAllString(description, "")
	for _, match := range bugImagePattern.FindAllStringSubmatch(description, -1) {
		url := match[1]
		if url == "" {
			url = html.UnescapeString(match[2])
		}
		if !seen[url] {
			seen[url] = true
			urls = append(urls, url)
		}
	}
	text := bugImagePattern.ReplaceAllString(description, "")
	text = descriptionBreak.ReplaceAllString(text, "\n")
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), urls
}
