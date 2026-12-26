// Package prompts embeds the WhatsApp connector's MCP tool descriptions and JSON input schemas
// (mcp/<tool>.md: description, blank line, then ```json schema block) and its inbox kind descriptions.
package prompts

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"text/template"
)

//go:embed mcp/*.md agent_chat.md
var files embed.FS

// AgentChatInput holds template fields rendered into the /agent opening or follow-up prompt.
type AgentChatInput struct {
	Title         string
	Prefix        string
	Suffix        string
	Task          string
	Context       string
	RequestID     string
	Launcher      string
	Machine       string
	Sender        string
	Resumed       bool
	DirectSession bool
	Restarted     string
}

var agentChatTmpl = loadAgentChatTemplate()

func loadAgentChatTemplate() *template.Template {
	raw, err := files.ReadFile("agent_chat.md")
	if err != nil {
		panic("prompts: " + err.Error())
	}
	return template.Must(template.New("agent_chat.md").Funcs(template.FuncMap{
		"ctx": ContextBody,
	}).Parse(strings.ReplaceAll(string(raw), "\r\n", "\n")))
}

// closingTag matches anything a reader could take for the end of a canonical or legacy
// context block: either name, any case, and optional spaces around the slash or before '>'.
var closingTag = regexp.MustCompile(`(?i)<\s*/\s*(?:jarvis|persona)-context\s*>`)

// ContextBody sanitizes untrusted text placed inside a <persona-context> block so nothing from
// chat history, quoted messages, display names, or knowledge-base summaries can close the block
// and escape into the owner's request. Closing tags are removed, and any tag formed by that
// removal has its leading '<' escaped as '&lt;'.
func ContextBody(s string) string {
	s = closingTag.ReplaceAllString(s, "")
	return closingTag.ReplaceAllStringFunc(s, func(tag string) string { return "&lt;" + tag[1:] })
}

// RenderAgentChat renders the WhatsApp /agent prompt template for in.
func RenderAgentChat(in AgentChatInput) string {
	var b bytes.Buffer
	if err := agentChatTmpl.Execute(&b, in); err != nil {
		panic("prompts: render agent_chat: " + err.Error())
	}
	return b.String()
}

// MCPTool is one MCP tool definition exposed to the assistant and subscriptions catalog.
type MCPTool struct {
	Name        string
	Description string
	InputSchema json.RawMessage // compact JSON
}

var mcpTools = loadMCP()

const schemaFence = "\n\n```json\n"

func loadMCP() map[string]MCPTool {
	out := map[string]MCPTool{}
	err := fs.WalkDir(files, "mcp", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		desc, rest, ok := strings.Cut(text, schemaFence)
		schema, ok2 := strings.CutSuffix(rest, "\n```\n")
		if !ok2 {
			schema, ok2 = strings.CutSuffix(rest, "\n```")
		}
		if !ok || !ok2 || desc == "" {
			return fmt.Errorf("%s: want the description, an empty line and a ```json block with the input schema", p)
		}
		var b bytes.Buffer
		if err := json.Compact(&b, []byte(schema)); err != nil {
			return fmt.Errorf("%s: input schema: %w", p, err)
		}
		name := strings.TrimSuffix(path.Base(p), ".md")
		out[name] = MCPTool{Name: name, Description: desc, InputSchema: b.Bytes()}
		return nil
	})
	if err != nil {
		panic("prompts: " + err.Error())
	}
	return out
}

// Tool returns the MCP tool named name; an unknown name is a bug and panics.
func Tool(name string) MCPTool {
	t, ok := mcpTools[name]
	if !ok {
		panic("prompts: no MCP tool " + name)
	}
	return t
}

// ToolNames lists every tool embedded here.
func ToolNames() []string {
	out := make([]string, 0, len(mcpTools))
	for n := range mcpTools {
		out = append(out, n)
	}
	return out
}

// KindDescriptions tells the inbox triage model what each WhatsApp inbox kind means.
var KindDescriptions = map[string]string{
	"dm":      "WhatsApp 里有人私聊用户，还没读",
	"mention": "WhatsApp 群里 @ 了用户，或回复了用户的消息",
}
