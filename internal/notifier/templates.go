package notifier

import (
	"bytes"
	"net/url"
	"regexp"
	"strings"
	"text/template"
)

// validHeaderKey matches RFC 7230 token characters (alphanumeric + -)
var validHeaderKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)

// sanitizeHeaderKey validates and returns a safe header key name.
func sanitizeHeaderKey(key string) string {
	if !validHeaderKey.MatchString(key) {
		return "x-diverge-env"
	}
	return key
}

func sanitizeMarkdown(s string) string {
	s = strings.ReplaceAll(s, "\\|", "|")
	s = strings.ReplaceAll(s, "\\`", "`")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "@\u200b", "@")

	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "`", "\\`")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "@", "@\u200b")
	return s
}

var safeShellArg = regexp.MustCompile(`^[A-Za-z0-9._:/@-]+$`)

func shellEscape(s string) string {
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return strings.ReplaceAll(s, "'", `'\''`)
}

func shellDoubleQuoteEscape(s string) string {
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, `$`, `\$`)
	return s
}

func shellArg(s string) string {
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	if safeShellArg.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func setRawQueryParam(rawQuery, key, value string) string {
	var parts []string
	if rawQuery != "" {
		for _, part := range strings.Split(rawQuery, "&") {
			if part == "" {
				continue
			}
			k := part
			if eq := strings.IndexByte(part, '='); eq >= 0 {
				k = part[:eq]
			}
			if decoded, err := url.QueryUnescape(k); err == nil && decoded == key {
				continue
			}
			if k == key {
				continue
			}
			parts = append(parts, part)
		}
	}
	parts = append(parts, url.QueryEscape(key)+"="+url.QueryEscape(value))
	return strings.Join(parts, "&")
}

func buildDivergeEnvLink(rawURL, headerValue, fallbackName string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	envVal := strings.TrimSpace(headerValue)
	if envVal == "" {
		envVal = fallbackName
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return trimmed
	}
	if envVal != "" {
		parsed.RawQuery = setRawQueryParam(parsed.RawQuery, "_diverge_env", envVal)
	}
	return parsed.String()
}

func buildDivergeExitLink(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return trimmed
	}
	parsed.RawQuery = setRawQueryParam(parsed.RawQuery, "_diverge_env", "clear")
	return parsed.String()
}

var funcMap = template.FuncMap{
	"sanitize":               sanitizeMarkdown,
	"shellEscape":            shellEscape,
	"shellDoubleQuoteEscape": shellDoubleQuoteEscape,
	"shellArg":               shellArg,
	"magicLink":              buildDivergeEnvLink,
	"exitLink":               buildDivergeExitLink,
}

var (
	createdTemplate  = template.Must(template.New("created").Funcs(funcMap).Parse(createdTmplStr))
	readyTemplate    = template.Must(template.New("ready").Funcs(funcMap).Parse(readyTmplStr))
	failedTemplate   = template.Must(template.New("failed").Funcs(funcMap).Parse(failedTmplStr))
	teardownTemplate = template.Must(template.New("teardown").Funcs(funcMap).Parse(teardownTmplStr))
)

const createdTmplStr = `## 🚀 Diverge Preview Environment

| Field | Value |
|-------|-------|
| **Status** | ⏳ Deploying... |
| **Environment** | ` + "`{{.Name | sanitize}}`" + ` |
| **Branch** | ` + "`{{.Branch | sanitize}}`" + ` |
| **Deploy Mode** | {{.Mode | sanitize}} |
| **Routing** | {{.RoutingMode | sanitize}} |

### Services Being Deployed
{{range .Services}}- ⏳ {{. | sanitize}}
{{end}}
---
_Powered by [Diverge](https://github.com/divergedev/diverge) • Environment will auto-expire in {{.TTL}}_`

const readyTmplStr = `## 🟢 Diverge Preview Environment — Ready!

| Field | Value |
|-------|-------|
| **Status** | ✅ Running |
{{- if .URL}}
| **URL** | [🔗 Open Preview]({{.URL}}){{if .BaseURL}} • [✨ 1-Click Magic Link]({{magicLink .BaseURL .HeaderValue .Name}}) ([Exit Preview]({{exitLink .BaseURL}})){{else if .URL}} • [✨ 1-Click Magic Link]({{magicLink .URL .HeaderValue .Name}}) ([Exit Preview]({{exitLink .URL}})){{end}} |
{{- end}}
| **Environment** | ` + "`{{.Name | sanitize}}`" + ` |
| **Branch** | ` + "`{{.Branch | sanitize}}`" + ` |
| **Deploy Mode** | {{.Mode | sanitize}} ({{.NumServices}} services deployed) |
{{- if .DatabaseSummary}}
| **Database** | {{.DatabaseSummary}} |
{{- end}}
{{- if .AsyncSummary}}
| **Async / Storage** | {{.AsyncSummary}} |
{{- end}}
{{- if .CostSummary}}
| **Est. Cost** | {{.CostSummary}} |
{{- end}}
| **Deployed In** | {{.Duration}} |
{{- if .DriftWarning}}

> [!WARNING]
> **Baseline Drift Detected:** {{.DriftWarning}} (run ` + "`kubectl annotate env {{.Name | sanitize}} divergedev.com/drift-policy=sync --overwrite`" + ` to auto-refresh)
{{- end}}

### Services
{{range .Services}}- ✅ {{. | sanitize}}
{{end}}
{{if .BaseURL}}### Quick Access
` + "```\n" + `curl -H {{if .HeaderValue}}'{{.HeaderKey | sanitize}}: {{.HeaderValue | shellEscape}}'{{else}}"{{.HeaderKey | sanitize}}: {{.Name | shellDoubleQuoteEscape}}"{{end}} {{.BaseURL | shellArg}}
diverge verify {{.Name | shellArg}} --compare-baseline
diverge open {{.Name | shellArg}} --magic
` + "```\n" + `
> 💡 **Tip:** Open via 1-click [Magic Link]({{magicLink .BaseURL .HeaderValue .Name}}) ([Exit Preview]({{exitLink .BaseURL}})), use the Diverge browser extension, or add the header ` + "`{{.HeaderKey | sanitize}}: {{if .HeaderValue}}{{.HeaderValue | sanitize}}{{else}}{{.Name | sanitize}}{{end}}`" + ` to route traffic to this preview.
{{end}}
---
_Powered by [Diverge](https://github.com/divergedev/diverge) • Expires {{.ExpiryTime}}_`

const failedTmplStr = `## 🔴 Diverge Preview Environment — Failed

| Field | Value |
|-------|-------|
| **Status** | ❌ Failed |
| **Environment** | ` + "`{{.Name | sanitize}}`" + ` |
| **Reason** | {{.Reason | sanitize}} |

### Conditions
{{range .Conditions}}- {{.Icon}} {{.Type | sanitize}}: {{.Message | sanitize}}
{{end}}
Check the controller logs for details:
` + "```\n" + `kubectl logs -l app=diverge-controller -n diverge-system
` + "```\n"

const teardownTmplStr = `## 🗑️ Diverge Preview Environment — Destroyed

Environment ` + "`{{.Name | sanitize}}`" + ` has been cleaned up.
**Reason:** {{.Reason | sanitize}}`

// TemplateData holds the values passed to notification message templates.
type TemplateData struct {
	Name            string
	Branch          string
	Mode            string
	RoutingMode     string
	Services        []string
	TTL             string
	URL             string
	NumServices     int
	Duration        string
	BaseURL         string
	ExpiryTime      string
	Reason          string
	HeaderKey       string // routing header key (defaults to x-diverge-env)
	HeaderValue     string // optional routing header value (defaults to Name)
	DatabaseSummary string
	AsyncSummary    string
	CostSummary     string
	DriftWarning    string
	Conditions      []ConditionData
}

// ConditionData represents a single status condition for template rendering.
type ConditionData struct {
	Icon    string
	Type    string
	Message string
}

func renderTemplate(tmpl *template.Template, data any) (string, error) {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}
