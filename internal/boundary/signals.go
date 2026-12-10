package boundary

import (
	"regexp"
	"strings"
)

type Signals struct {
	Backend  []string `json:"backend"`
	Frontend []string `json:"frontend"`
}

type signalRule struct {
	label   string
	pattern *regexp.Regexp
}

var backendRules = []signalRule{
	{"HTTP error status", regexp.MustCompile(`(?i)\b(?:http(?:/\d(?:\.\d)?)?(?:\s+(?:status|error|response)(?:\s+code)?)?|status(?:\s*code)?|response(?:\s+code)?)["']?\s*[:=]?\s*["']?(?:403|5(?:\d\d|xx))\b|\b(?:403\s+forbidden|50[0-9]\s+(?:internal server error|bad gateway|service unavailable|gateway timeout))\b`)},
	{"server stack trace", regexp.MustCompile(`(?im)\b(?:java(?:x)?\.[\w.]+(?:exception|error)|at [\w.]+\([\w$]+\.java:\d+\)|caused by: [\w.]+exception|traceback \(most recent call last\)|goroutine \d+ \[|panic: runtime error|sqlstate\b)`)},
	{"database or RPC failure", regexp.MustCompile(`(?i)\b(?:sql syntax|deadlock detected|duplicate key|connection refused|(?:rpc|database|mysql|postgresql|redis)\s+(?:error|timeout|failure|failed|unavailable)|relation .+ does not exist)\b|数据库(?:报错|错误|超时)|RPC(?:调用)?(?:失败|超时)`)},
	{"backend contract change", regexp.MustCompile(`(?i)\b(?:(?:backend|server|api|response)\b[^.\n]{0,48}\b(?:(?:enum|schema|field|contract)\b[^.\n]{0,24}\b(?:missing|changed|removed|unknown|mismatch)|(?:missing|changed|removed|unknown)\s+(?:enum|schema|field|contract))|(?:missing|changed|removed|unknown)\b[^.\n]{0,24}\b(?:backend|server|api|response)\s+(?:enum|schema|field|contract))\b|(?:后端|接口|响应|返回)(?:的)?(?:枚举|字段|结构|契约)(?:变更|缺失|不一致|错误)`)},
}

var frontendRules = []signalRule{
	{"CSS or layout", regexp.MustCompile(`(?i)\b(?:css|layout|styl(?:e|es|ing)|misalign(?:ed|ment)?|overlaps?|overflow|z-index|padding|alignment)\b|样式|布局|错位|遮挡|溢出|对齐`)},
	{"browser or DOM error", regexp.MustCompile(`(?i)\b(?:domexception|(?:uncaught\s+)?typeerror|(?:uncaught\s+)?referenceerror|cannot read propert(?:y|ies)|(?:browser|console)\s+(?:error|exception))\b|浏览器(?:报错|控制台)`)},
	{"client component or validation", regexp.MustCompile(`(?i)\b(?:component state|form validation|client(?:-side)? validation|button\s+(?:is\s+)?(?:broken|unresponsive)|button\s+(?:doesn't|does not)\s+respond)\b|组件状态|表单校验|前端校验|按钮(?:无响应|点不了)`)},
	{"frontend request parameter", regexp.MustCompile(`(?i)\b(?:(?:wrong|incorrect|missing|invalid)\s+(?:request|query)\s+param(?:eter)?s?|(?:client|frontend)\s+(?:sends?|sent)\s+(?:the\s+)?wrong\b)|(?:请求|前端)(?:参数错误|传参错误|传错参数|少传参数)`)},
}

func ExtractSignals(report Report) Signals {
	parts := []string{report.Title, report.Description, report.ExtraContext}
	parts = append(parts, report.AttachmentText...)
	parts = append(parts, report.Logs...)
	content := strings.Join(parts, "\n")
	return Signals{Backend: matchingSignals(backendRules, content), Frontend: matchingSignals(frontendRules, content)}
}

func matchingSignals(rules []signalRule, content string) []string {
	matches := []string{}
	for _, rule := range rules {
		if rule.pattern.MatchString(content) {
			matches = append(matches, rule.label)
		}
	}
	return matches
}
