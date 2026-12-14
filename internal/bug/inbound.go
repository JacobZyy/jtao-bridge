package bug

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/boundary"
	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/gateway"
)

// A direct message is no more evidence of a story than an unbound group.
// Legacy space-only bindings still provide triage context when no story is bound.
func inboundProject(projects []config.BugProjectConfig, chatID string) config.BugProjectConfig {
	if chatID == "" {
		return config.BugProjectConfig{}
	}
	var story, legacy config.BugProjectConfig
	var legacyCount int
	for _, project := range projects {
		if !project.Enabled || project.Archived || !slices.Contains(project.FeishuChatIDs, chatID) {
			continue
		}
		if project.MeegleStoryID == "" {
			legacy = project
			legacyCount++
			continue
		}
		if story.ID != "" {
			return config.BugProjectConfig{}
		}
		story = project
	}
	if story.ID == "" && legacyCount == 1 {
		return legacy
	}
	return story
}

var (
	leadingMention  = regexp.MustCompile(`^@[^\s:：]+[\s:：]+`)
	explicitReport  = regexp.MustCompile(`(?i)^(?:/bug\s+|(?:bug(?: report)?|defect|缺陷|故障)\s*[:：]\s*)(?s)(.+)$`)
	bugContext      = regexp.MustCompile(`(?i)\b(?:app|browser|button|checkout|component|dialog|download|form|header|icon|layout|login|menu|page|screen|selector|spinner|tab|ui|upload|website)\b|按钮|订单|页面|界面|组件|接口|登录|表单|弹窗|闪退|白屏`)
	bugSymptom      = regexp.MustCompile(`(?i)\b(?:broken|regression|crashes?|hangs|stuck|unresponsive|misaligned|fails?\s+to|failed\s+to|throws?\s+(?:an?\s+)?(?:error|\w*exception|typeerror)|not\s+working|does(?:n't| not)\s+(?:work|load|display|open|respond|submit)|(?:cannot|can't)\s+(?:save|load|open|submit|click|log in)|(?:returns?|gets?|got)\s+(?:an?\s+)?(?:error|403|5\d\d))\b|无法|打不开|点不了|没(?:有)?反应|无响应|报错|闪退|白屏|错位|崩溃|加载失败`)
	generalQuestion = regexp.MustCompile(`(?i)^(?:please\s+)?(?:what (?:is|are)|how (?:does|do|to)|explain|tell me about|summarize)\b|^(?:什么是|请解释|帮我总结)`)
)

func inboundReport(event gateway.InboundEvent) (boundary.Report, bool) {
	if _, _, isCommand := gateway.ParseControlCommand(event); isCommand {
		return boundary.Report{}, false
	}
	var content string
	switch event.MessageType {
	case "text", "":
		content = event.Content
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(content), &body) == nil && body.Text != "" {
			content = body.Text
		}
	case "post":
		content = postText(event.Content)
	default:
		return boundary.Report{}, false
	}
	content = strings.TrimSpace(content)
	for len(event.MentionOpenIDs) > 0 {
		next := leadingMention.ReplaceAllString(content, "")
		if next == content {
			break
		}
		content = next
	}
	if explicit := explicitReport.FindStringSubmatch(content); explicit != nil {
		content = strings.TrimSpace(explicit[1])
	} else if generalQuestion.MatchString(content) || !hasBugSymptom(content) {
		return boundary.Report{}, false
	}
	if content == "" {
		return boundary.Report{}, false
	}
	title, _, _ := strings.Cut(content, "\n")
	return boundary.Report{Title: strings.TrimSpace(title), Description: content}, true
}

func hasBugSymptom(content string) bool {
	if bugContext.MatchString(content) && bugSymptom.MatchString(content) {
		return true
	}
	signals := boundary.ExtractSignals(boundary.Report{Description: content})
	return len(signals.Backend) > 0 || slices.Contains(signals.Frontend, "browser or DOM error")
}

type postBody struct {
	Title   string `json:"title"`
	Content [][]struct {
		Tag  string `json:"tag"`
		Text string `json:"text"`
	} `json:"content"`
}

func postText(raw string) string {
	var post postBody
	if json.Unmarshal([]byte(raw), &post) != nil {
		return ""
	}
	if post.Title == "" && post.Content == nil {
		var localized map[string]postBody
		if json.Unmarshal([]byte(raw), &localized) != nil {
			return ""
		}
		for _, locale := range []string{"zh_cn", "en_us", "ja_jp"} {
			if candidate, ok := localized[locale]; ok {
				post = candidate
				break
			}
		}
	}
	lines := []string{post.Title}
	for _, row := range post.Content {
		var line strings.Builder
		for _, element := range row {
			if element.Tag == "text" || element.Tag == "a" {
				line.WriteString(element.Text)
			}
		}
		lines = append(lines, line.String())
	}
	return strings.Join(lines, "\n")
}
