package gateway

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
)

var leadingAtMentions = regexp.MustCompile(`^(?:@[^\s\p{Z}:：]+[\s\p{Z}:：]+)+`)

// ParseControlCommand returns the command name without its slash and the remaining text.
func ParseControlCommand(event InboundEvent) (cmd string, args string, ok bool) {
	if event.MessageType != "" && event.MessageType != "text" {
		return "", "", false
	}
	content := strings.TrimSpace(event.Content)
	var body struct {
		Text string `json:"text"`
	}
	if strings.HasPrefix(content, "{") && json.Unmarshal([]byte(content), &body) == nil {
		content = body.Text
	}
	content = leadingAtMentions.ReplaceAllString(strings.TrimSpace(content), "")

	command := content
	if end := strings.IndexFunc(content, unicode.IsSpace); end >= 0 {
		command, args = content[:end], strings.TrimSpace(content[end:])
	}
	switch command {
	case "/bind", "/unbind", "/sync", "/status":
		return command[1:], args, true
	default:
		return "", "", false
	}
}
