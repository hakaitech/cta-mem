package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// jsonlArchiveDir is overridable via CTA_JSONL_DIR for hosts without /mnt (e.g. macOS).
var jsonlArchiveDir = func() string {
	if v := os.Getenv("CTA_JSONL_DIR"); v != "" {
		return v
	}
	return "/mnt/hs_data/CTA/jsonl"
}()

var ingestSessionID string

func init() {
	ingestCmd.Flags().StringVar(&ingestSessionID, "session", "", "CTA session ID to associate with the memory")
	rootCmd.AddCommand(ingestCmd)
}

var ingestCmd = &cobra.Command{
	Use:   "ingest <session.jsonl>",
	Short: "Ingest a Claude Code JSONL session into memory",
	Long: `Parse a Claude Code session JSONL file, extract conversation turns,
render them as tagged <step>/<turn> text, and store as a context memory.

The JSONL file is also archived to /mnt/hs_data/CTA/jsonl/.

  cta-mem ingest path/to/session.jsonl
  cta-mem ingest path/to/session.jsonl --session ctx-20260410-001`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return ingestFile(args[0], ingestSessionID)
	},
}

// --- JSONL schema types ---

type jsonlEntry struct {
	Type      string    `json:"type"`
	UUID      string    `json:"uuid"`
	SessionID string    `json:"sessionId"`
	Slug      string    `json:"slug"`
	Timestamp string    `json:"timestamp"`
	Message   *jsonlMsg `json:"message"`
}

type jsonlMsg struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Name      string          `json:"name,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
}

// --- Extracted turn ---

type parsedTurn struct {
	Role        string   // "user", "assistant", "tool_result"
	Text        string   // main text content
	ToolNames   []string // tool names used (assistant turns)
	ToolSummary []string // brief tool input summaries
}

// --- Constants ---

const (
	// maxPartBytes is the target ceiling for a single memory's tagged content.
	// Embedding truncates at 4000 chars, but we keep full content in DB for
	// search/retrieval. Parts are split at this boundary so each part produces
	// a meaningful embedding without severe truncation.
	maxPartBytes = 3800
)

// --- Main orchestrator ---

func ingestFile(filePath string, sessionID string) error {
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("resolve path: %w", err)
	}

	format, err := detectJSONLFormat(absPath)
	if err != nil {
		return err
	}

	var slug string
	var turns []parsedTurn

	if format == "codex" {
		slug, turns, err = parseCodexSession(absPath)
		if err != nil {
			return err
		}
	} else {
		slug, turns, err = parseJSONLSession(absPath)
		if err != nil {
			return err
		}
	}

	if len(turns) == 0 {
		return fmt.Errorf("no conversation turns found in %s", absPath)
	}

	// Build base name
	baseName := slug
	if baseName == "" {
		baseName = strings.TrimSuffix(filepath.Base(absPath), filepath.Ext(absPath))
	}

	// Archive JSONL file
	archivePath, err := archiveJSONL(absPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not archive JSONL: %v\n", err)
		archivePath = absPath
	} else {
		fmt.Printf("Archived to %s\n", archivePath)
	}

	// Split turns into parts that fit within embedding budget
	parts := splitTurnsToParts(turns)

	ctx := context.Background()
	pool, err := getPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()

	var sessPtr *string
	if sessionID != "" {
		sessPtr = &sessionID
	}

	totalParts := len(parts)
	var ids []int

	sourceTag := "claude-code"
	if format == "codex" {
		sourceTag = "codex"
	}

	for pi, part := range parts {
		partNum := pi + 1

		// Render this part's tagged text
		tagged := renderTaggedTextRange(part.turns, part.startIdx)

		// Build part-specific metadata
		name := baseName
		if totalParts > 1 {
			name = fmt.Sprintf("%s [part %d/%d]", baseName, partNum, totalParts)
		}

		// Smart description: summarize what this part covers
		description := buildPartDescription(baseName, part, partNum, totalParts)

		// Unique file_path per part for upsert dedup
		fpKey := archivePath
		if totalParts > 1 {
			fpKey = fmt.Sprintf("%s#part%d", archivePath, partNum)
		}

		tags := []string{"session", "ingest", sourceTag}
		if totalParts > 1 {
			tags = append(tags, fmt.Sprintf("part-%d-of-%d", partNum, totalParts))
		}

		query := `
			INSERT INTO memories (session_id, name, type, description, content, file_path, tags)
			VALUES ($1, $2, 'context', $3, $4, $5, $6)
			ON CONFLICT (file_path) DO UPDATE SET
				session_id  = EXCLUDED.session_id,
				name        = EXCLUDED.name,
				type        = EXCLUDED.type,
				description = EXCLUDED.description,
				content     = EXCLUDED.content,
				tags        = EXCLUDED.tags,
				updated_at  = now()
			RETURNING id
		`

		// Sanitize all text fields to remove invalid UTF-8 sequences
		// (Codex sessions occasionally contain broken multi-byte chars)
		tagged = strings.ToValidUTF8(tagged, "")
		name = strings.ToValidUTF8(name, "")
		description = strings.ToValidUTF8(description, "")

		var id int
		err = pool.QueryRow(ctx, query,
			sessPtr, name, description, tagged, fpKey, tags,
		).Scan(&id)
		if err != nil {
			return fmt.Errorf("upsert part %d failed: %w", partNum, err)
		}

		ids = append(ids, id)
		fmt.Printf("Indexed memory #%d: %s (context) [%s]\n", id, name, fpKey)
		fmt.Printf("  turns %d-%d, %d bytes tagged text\n",
			part.startIdx+1, part.startIdx+len(part.turns), len(tagged))
	}

	// If multi-part, create a parent gem that indexes all children
	var parentID int
	if totalParts > 1 {
		parentContent := buildParentGemContent(baseName, turns, parts, ids)
		parentDesc := buildParentGemDescription(baseName, turns, parts)
		parentFP := archivePath + "#parent"
		parentTags := []string{"session", "ingest", sourceTag, "parent-gem",
			fmt.Sprintf("parts-%d", totalParts)}

		// Sanitize parent gem content
		parentContent = strings.ToValidUTF8(parentContent, "")
		parentDesc = strings.ToValidUTF8(parentDesc, "")

		var pid int
		err = pool.QueryRow(ctx, `
			INSERT INTO memories (session_id, name, type, description, content, file_path, tags)
			VALUES ($1, $2, 'context', $3, $4, $5, $6)
			ON CONFLICT (file_path) DO UPDATE SET
				session_id  = EXCLUDED.session_id,
				name        = EXCLUDED.name,
				type        = EXCLUDED.type,
				description = EXCLUDED.description,
				content     = EXCLUDED.content,
				tags        = EXCLUDED.tags,
				updated_at  = now()
			RETURNING id`,
			sessPtr, baseName, parentDesc, parentContent, parentFP, parentTags,
		).Scan(&pid)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: parent gem upsert failed: %v\n", err)
		} else {
			parentID = pid
			ids = append([]int{pid}, ids...) // embed parent too
			fmt.Printf("Indexed parent gem #%d: %s → children %v\n", pid, baseName, ids[1:])
		}
	}

	// Embed all memories (parent + parts)
	if isEmbedAvailable() && len(ids) > 0 {
		fmt.Printf("Embedding %d memory(s)...\n", len(ids))
		for _, id := range ids {
			if err := embedMemory(ctx, pool, id); err != nil {
				fmt.Fprintf(os.Stderr, "  Warning: embed #%d failed: %v\n", id, err)
			}
		}
	}

	if parentID > 0 {
		fmt.Printf("\nIngested %d turns across %d part(s) from %s\n", len(turns), totalParts, baseName)
		fmt.Printf("Parent gem: #%d | Children: %v\n", parentID, ids[1:])
	} else {
		fmt.Printf("\nIngested %d turns as single memory from %s\n", len(turns), baseName)
	}
	return nil
}

// --- Part splitting ---

type turnPart struct {
	turns    []parsedTurn
	startIdx int // global turn index offset (0-based)
}

// splitTurnsToParts groups turns into chunks whose rendered tagged text
// stays under maxPartBytes. Splits on turn boundaries only.
func splitTurnsToParts(turns []parsedTurn) []turnPart {
	if len(turns) == 0 {
		return nil
	}

	// Quick path: if everything fits in one part, don't split
	full := renderTaggedText(turns)
	if len(full) <= maxPartBytes {
		return []turnPart{{turns: turns, startIdx: 0}}
	}

	var parts []turnPart
	var current []parsedTurn
	currentSize := 0
	globalIdx := 0

	for _, t := range turns {
		rendered := renderSingleTurn(t, globalIdx+len(current))
		rSize := len(rendered)

		// If adding this turn would exceed budget, flush current part
		if currentSize+rSize > maxPartBytes && len(current) > 0 {
			parts = append(parts, turnPart{
				turns:    current,
				startIdx: globalIdx,
			})
			globalIdx += len(current)
			current = nil
			currentSize = 0
		}

		current = append(current, t)
		currentSize += rSize
	}

	// Flush remaining
	if len(current) > 0 {
		parts = append(parts, turnPart{
			turns:    current,
			startIdx: globalIdx,
		})
	}

	return parts
}

// renderSingleTurn renders one turn's tagged text for size estimation.
func renderSingleTurn(t parsedTurn, idx int) string {
	var b strings.Builder
	n := idx + 1
	b.WriteString(fmt.Sprintf("<step name=\"turn-%d\">\n", n))
	switch t.Role {
	case "user":
		b.WriteString(fmt.Sprintf("<turn role=\"user\">%s</turn>\n", trimContent(t.Text, 500)))
	case "assistant":
		if t.Text != "" {
			b.WriteString(fmt.Sprintf("<turn role=\"assistant\">%s</turn>\n", trimContent(t.Text, 1000)))
		}
		for i, tool := range t.ToolNames {
			summary := tool
			if i < len(t.ToolSummary) {
				summary = t.ToolSummary[i]
			}
			b.WriteString(fmt.Sprintf("<turn role=\"tool\" name=\"%s\">%s</turn>\n", tool, summary))
		}
	case "tool_result":
		b.WriteString(fmt.Sprintf("<turn role=\"tool_result\">%s</turn>\n", trimContent(t.Text, 200)))
	}
	b.WriteString("</step>\n")
	return b.String()
}

// renderTaggedTextRange renders turns with correct global turn numbering.
func renderTaggedTextRange(turns []parsedTurn, startIdx int) string {
	var b strings.Builder
	for i, t := range turns {
		b.WriteString(renderSingleTurn(t, startIdx+i))
	}
	return b.String()
}

// --- Intelligent part descriptions ---

// buildPartDescription creates a descriptive summary for each part
// based on the roles and tools used in that part's turns.
func buildPartDescription(baseName string, part turnPart, partNum, totalParts int) string {
	userCount := 0
	assistantCount := 0
	toolSet := make(map[string]bool)

	// Extract first real user message as topic hint (skip system/command noise)
	firstUserMsg := ""

	for _, t := range part.turns {
		switch t.Role {
		case "user":
			userCount++
			if firstUserMsg == "" && t.Text != "" &&
				!strings.HasPrefix(t.Text, "<local-command") &&
				!strings.HasPrefix(t.Text, "<command-name>") &&
				!strings.HasPrefix(t.Text, "[Request interrupted") {
				firstUserMsg = t.Text
			}
		case "assistant":
			assistantCount++
		}
		for _, tool := range t.ToolNames {
			toolSet[tool] = true
		}
	}

	// Truncate first user message for use as topic hint
	if len(firstUserMsg) > 100 {
		firstUserMsg = firstUserMsg[:100] + "..."
	}

	var desc strings.Builder

	if totalParts == 1 {
		desc.WriteString(fmt.Sprintf("Session: %s | %d turns", baseName, len(part.turns)))
	} else {
		desc.WriteString(fmt.Sprintf("Session: %s part %d/%d | turns %d-%d",
			baseName, partNum, totalParts,
			part.startIdx+1, part.startIdx+len(part.turns)))
	}

	// Add tool summary
	if len(toolSet) > 0 {
		tools := make([]string, 0, len(toolSet))
		for t := range toolSet {
			tools = append(tools, t)
		}
		// Keep top 5 tools
		if len(tools) > 5 {
			tools = tools[:5]
		}
		desc.WriteString(fmt.Sprintf(" | tools: %s", strings.Join(tools, ", ")))
	}

	// Add topic hint from first user message
	if firstUserMsg != "" {
		desc.WriteString(fmt.Sprintf(" | topic: %s", firstUserMsg))
	}

	return desc.String()
}

// --- Parent gem construction ---

// buildParentGemDescription creates a dense, search-optimized description
// for the parent gem. This is THE primary retrieval surface — it needs to
// capture the session's essence in one line so hybrid search finds it.
func buildParentGemDescription(baseName string, allTurns []parsedTurn, parts []turnPart) string {
	// Collect all unique user topics (first real message from each part)
	var topics []string
	seen := make(map[string]bool)
	for _, part := range parts {
		for _, t := range part.turns {
			if t.Role == "user" && t.Text != "" &&
				!strings.HasPrefix(t.Text, "<local-command") &&
				!strings.HasPrefix(t.Text, "<command-name>") &&
				!strings.HasPrefix(t.Text, "[Request interrupted") {
				short := t.Text
				if len(short) > 80 {
					short = short[:80] + "..."
				}
				if !seen[short] {
					seen[short] = true
					topics = append(topics, short)
				}
				break // only first per part
			}
		}
	}

	// Collect all tools across entire session
	toolSet := make(map[string]bool)
	for _, t := range allTurns {
		for _, tool := range t.ToolNames {
			// Strip MCP prefixes for readability
			short := tool
			if idx := strings.LastIndex(tool, "__"); idx >= 0 {
				short = tool[idx+2:]
			}
			toolSet[short] = true
		}
	}
	tools := make([]string, 0, len(toolSet))
	for t := range toolSet {
		tools = append(tools, t)
	}
	if len(tools) > 8 {
		tools = tools[:8]
	}

	var desc strings.Builder
	desc.WriteString(fmt.Sprintf("Claude Code session '%s' | %d turns, %d parts",
		baseName, len(allTurns), len(parts)))

	if len(tools) > 0 {
		desc.WriteString(fmt.Sprintf(" | tools: %s", strings.Join(tools, ", ")))
	}

	if len(topics) > 0 {
		// Use first 2 topics as the key search surface
		topicLimit := 2
		if len(topics) < topicLimit {
			topicLimit = len(topics)
		}
		desc.WriteString(fmt.Sprintf(" | topics: %s", strings.Join(topics[:topicLimit], "; ")))
	}

	return desc.String()
}

// buildParentGemContent creates the parent gem's body — a structured index
// that points to all child parts with their turn ranges, tools, and topics.
// This is stored in DB for retrieval but also contributes to the embedding.
func buildParentGemContent(baseName string, allTurns []parsedTurn, parts []turnPart, childIDs []int) string {
	var b strings.Builder

	b.WriteString("<step name=\"session-index\">\n")
	b.WriteString(fmt.Sprintf("<turn role=\"name\">%s</turn>\n", baseName))
	b.WriteString(fmt.Sprintf("<turn role=\"scope\">%d turns across %d parts</turn>\n",
		len(allTurns), len(parts)))
	b.WriteString("</step>\n")

	// Per-part index entries
	for pi, part := range parts {
		partNum := pi + 1
		childID := 0
		if pi < len(childIDs) {
			childID = childIDs[pi]
		}

		b.WriteString(fmt.Sprintf("<step name=\"part-%d\">\n", partNum))
		b.WriteString(fmt.Sprintf("<turn role=\"ref\" memory-id=\"%d\">part %d/%d</turn>\n",
			childID, partNum, len(parts)))
		b.WriteString(fmt.Sprintf("<turn role=\"range\">turns %d-%d</turn>\n",
			part.startIdx+1, part.startIdx+len(part.turns)))

		// Tools in this part
		partTools := make(map[string]bool)
		for _, t := range part.turns {
			for _, tool := range t.ToolNames {
				short := tool
				if idx := strings.LastIndex(tool, "__"); idx >= 0 {
					short = tool[idx+2:]
				}
				partTools[short] = true
			}
		}
		if len(partTools) > 0 {
			tools := make([]string, 0, len(partTools))
			for t := range partTools {
				tools = append(tools, t)
			}
			if len(tools) > 5 {
				tools = tools[:5]
			}
			b.WriteString(fmt.Sprintf("<turn role=\"tools\">%s</turn>\n", strings.Join(tools, ", ")))
		}

		// Topic from first user message in this part
		for _, t := range part.turns {
			if t.Role == "user" && t.Text != "" &&
				!strings.HasPrefix(t.Text, "<local-command") &&
				!strings.HasPrefix(t.Text, "<command-name>") &&
				!strings.HasPrefix(t.Text, "[Request interrupted") {
				topic := t.Text
				if len(topic) > 150 {
					topic = topic[:150] + "..."
				}
				b.WriteString(fmt.Sprintf("<turn role=\"topic\">%s</turn>\n", topic))
				break
			}
		}

		b.WriteString("</step>\n")
	}

	return b.String()
}

// --- JSONL parsing ---

func parseJSONLSession(filePath string) (slug string, turns []parsedTurn, err error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", nil, fmt.Errorf("open JSONL: %w", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024) // 10MB line buffer

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}

		var entry jsonlEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue // skip malformed lines
		}

		// Capture slug from first occurrence
		if slug == "" && entry.Slug != "" {
			slug = entry.Slug
		}

		// Only process user and assistant message types
		if entry.Type != "user" && entry.Type != "assistant" {
			continue
		}
		if entry.Message == nil || len(entry.Message.Content) == 0 {
			continue
		}

		turn := extractTurn(entry)
		if turn.Text != "" || len(turn.ToolNames) > 0 {
			turns = append(turns, turn)
		}
	}

	if err := scanner.Err(); err != nil {
		return "", nil, fmt.Errorf("scan JSONL: %w", err)
	}

	return slug, turns, nil
}

func extractTurn(entry jsonlEntry) parsedTurn {
	turn := parsedTurn{Role: entry.Type}

	raw := entry.Message.Content
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return turn
	}

	// Content can be a string or an array of blocks
	if trimmed[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			turn.Text = text
		}
		return turn
	}

	if trimmed[0] != '[' {
		return turn
	}

	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return turn
	}

	var textParts []string
	var toolNames []string
	var toolSummaries []string
	hasUserText := false
	toolResultCount := 0

	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				textParts = append(textParts, b.Text)
				hasUserText = true
			}

		case "tool_use":
			if b.Name != "" {
				toolNames = append(toolNames, b.Name)
				summary := summarizeToolInput(b.Name, b.Input)
				if summary != "" {
					toolSummaries = append(toolSummaries, fmt.Sprintf("%s: %s", b.Name, summary))
				}
			}

		case "tool_result":
			toolResultCount++
			resultText := extractToolResultText(b.Content)
			if resultText != "" {
				// Truncate long tool results
				if len(resultText) > 200 {
					resultText = resultText[:200] + "..."
				}
				textParts = append(textParts, resultText)
			}

			// Skip "thinking", "tool_reference", etc.
		}
	}

	turn.Text = strings.Join(textParts, "\n")
	turn.ToolNames = toolNames
	turn.ToolSummary = toolSummaries

	// If this is a "user" entry that's entirely tool results (no actual user text),
	// reclassify as tool_result
	if entry.Type == "user" && !hasUserText && toolResultCount > 0 {
		turn.Role = "tool_result"
	}

	return turn
}

func extractToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}

	// Could be a string
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	}

	// Could be an array of content blocks
	if trimmed[0] == '[' {
		var blocks []contentBlock
		if json.Unmarshal(raw, &blocks) == nil {
			var parts []string
			for _, b := range blocks {
				if b.Type == "text" && b.Text != "" {
					parts = append(parts, b.Text)
				}
			}
			return strings.Join(parts, "\n")
		}
	}

	return ""
}

func summarizeToolInput(toolName string, input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}

	var m map[string]interface{}
	if json.Unmarshal(input, &m) != nil {
		return ""
	}

	// Extract the most informative field per tool type
	switch toolName {
	case "Read", "Write", "Edit", "MultiEdit":
		if p, ok := m["file_path"].(string); ok {
			return p
		}
	case "Glob":
		if p, ok := m["pattern"].(string); ok {
			return p
		}
	case "Grep":
		if p, ok := m["pattern"].(string); ok {
			s := p
			if path, ok := m["path"].(string); ok {
				s += " in " + path
			}
			return s
		}
	case "Bash":
		if c, ok := m["command"].(string); ok {
			if len(c) > 120 {
				c = c[:120] + "..."
			}
			return c
		}
	case "Agent":
		if d, ok := m["description"].(string); ok {
			return d
		}
		if p, ok := m["prompt"].(string); ok {
			if len(p) > 120 {
				p = p[:120] + "..."
			}
			return p
		}
	case "WebSearch", "WebFetch":
		if q, ok := m["query"].(string); ok {
			return q
		}
		if u, ok := m["url"].(string); ok {
			return u
		}
	}

	// Generic fallback: first string value
	for _, v := range m {
		if s, ok := v.(string); ok && s != "" {
			if len(s) > 100 {
				s = s[:100] + "..."
			}
			return s
		}
	}

	return ""
}

// --- Tagged text rendering ---

// renderTaggedText renders all turns starting from index 0.
func renderTaggedText(turns []parsedTurn) string {
	return renderTaggedTextRange(turns, 0)
}

func trimContent(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

// --- File archival ---

func archiveJSONL(srcPath string) (string, error) {
	if err := os.MkdirAll(jsonlArchiveDir, 0755); err != nil {
		return "", fmt.Errorf("create archive dir: %w", err)
	}

	dstPath := filepath.Join(jsonlArchiveDir, filepath.Base(srcPath))

	src, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("open source: %w", err)
	}
	defer src.Close()

	dst, err := os.Create(dstPath)
	if err != nil {
		return "", fmt.Errorf("create destination: %w", err)
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		return "", fmt.Errorf("copy file: %w", err)
	}

	return dstPath, nil
}

type codexEntry struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMeta struct {
	ID            string `json:"id"`
	Timestamp     string `json:"timestamp"`
	CWD           string `json:"cwd"`
	ModelProvider string `json:"model_provider"`
	CLIVersion    string `json:"cli_version"`
}

type codexResponseItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Name      string          `json:"name"`
	CallID    string          `json:"call_id"`
	Arguments string          `json:"arguments"`
	Output    string          `json:"output"`
	Content   json.RawMessage `json:"content"`
}

type codexContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func detectJSONLFormat(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("open JSONL: %w", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &probe) != nil {
			return "claude", nil
		}

		switch probe.Type {
		case "session_meta":
			return "codex", nil
		case "user", "assistant":
			return "claude", nil
		default:
			return "claude", nil
		}
	}

	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan JSONL: %w", err)
	}

	return "claude", nil
}

func parseCodexSession(filePath string) (name string, turns []parsedTurn, err error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", nil, fmt.Errorf("open JSONL: %w", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)

	var currentAssistant *parsedTurn

	flushAssistant := func() {
		if currentAssistant == nil {
			return
		}
		if currentAssistant.Text != "" || len(currentAssistant.ToolNames) > 0 {
			turns = append(turns, *currentAssistant)
		}
		currentAssistant = nil
	}

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var entry codexEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}

		switch entry.Type {
		case "session_meta":
			if name == "" {
				var meta codexSessionMeta
				if json.Unmarshal(entry.Payload, &meta) == nil {
					ts := meta.Timestamp
					if strings.TrimSpace(ts) == "" {
						ts = entry.Timestamp
					}
					name = buildCodexSessionName(meta.ID, ts)
				}
			}

		case "event_msg", "turn_context":
			continue

		case "response_item":
			var item codexResponseItem
			if json.Unmarshal(entry.Payload, &item) != nil {
				continue
			}

			switch {
			case item.Role == "developer":
				continue

			case item.Type == "reasoning" || item.Type == "web_search_call":
				continue

			case item.Type == "function_call":
				if currentAssistant == nil {
					currentAssistant = &parsedTurn{Role: "assistant"}
				}
				if item.Name != "" {
					currentAssistant.ToolNames = append(currentAssistant.ToolNames, item.Name)
					summary := summarizeCodexToolInput(item.Name, item.Arguments)
					if summary != "" {
						currentAssistant.ToolSummary = append(currentAssistant.ToolSummary, fmt.Sprintf("%s: %s", item.Name, summary))
					}
				}

			case item.Type == "function_call_output":
				flushAssistant()
				output := strings.TrimSpace(item.Output)
				if output == "" {
					continue
				}
				if len(output) > 200 {
					output = output[:200] + "..."
				}
				turns = append(turns, parsedTurn{
					Role: "tool_result",
					Text: output,
				})

			case item.Role == "user":
				flushAssistant()
				text := extractCodexContentText(item.Content, "input_text")
				if text == "" {
					continue
				}
				turns = append(turns, parsedTurn{
					Role: "user",
					Text: text,
				})

			case item.Role == "assistant":
				flushAssistant()
				text := extractCodexContentText(item.Content, "output_text")
				currentAssistant = &parsedTurn{
					Role: "assistant",
					Text: text,
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return "", nil, fmt.Errorf("scan JSONL: %w", err)
	}

	flushAssistant()

	if name == "" {
		name = buildCodexSessionName("", "")
	}

	return name, turns, nil
}

func summarizeCodexToolInput(name string, argsJSON string) string {
	argsJSON = strings.TrimSpace(argsJSON)
	if argsJSON == "" {
		return ""
	}

	switch name {
	case "exec_command":
		var m map[string]interface{}
		if json.Unmarshal([]byte(argsJSON), &m) == nil {
			if cmd, ok := m["cmd"].(string); ok {
				return trimContent(cmd, 120)
			}
		}
	case "apply_patch":
		if p := extractPatchFilePath(argsJSON); p != "" {
			return p
		}
		return "patch applied"
	case "update_plan":
		return "plan update"
	}

	var m map[string]interface{}
	if json.Unmarshal([]byte(argsJSON), &m) != nil {
		return ""
	}

	if s := firstStringValue(m); s != "" {
		return trimContent(s, 100)
	}

	return ""
}

func buildCodexSessionName(id string, timestamp string) string {
	suffix := id
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	if suffix == "" {
		suffix = "session"
	}

	day := "unknown"
	if ts := parseCodexTimestamp(timestamp); !ts.IsZero() {
		day = ts.Format("20060102")
	}

	return fmt.Sprintf("codex-%s-%s", day, suffix)
}

func parseCodexTimestamp(timestamp string) time.Time {
	timestamp = strings.TrimSpace(timestamp)
	if timestamp == "" {
		return time.Time{}
	}

	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	}

	for _, layout := range formats {
		if ts, err := time.Parse(layout, timestamp); err == nil {
			return ts
		}
	}

	return time.Time{}
}

func extractCodexContentText(raw json.RawMessage, blockType string) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return ""
	}

	var blocks []codexContentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}

	var parts []string
	for _, block := range blocks {
		if block.Type == blockType && strings.TrimSpace(block.Text) != "" {
			parts = append(parts, block.Text)
		}
	}

	return strings.Join(parts, "\n")
}

func extractPatchFilePath(patch string) string {
	lines := strings.Split(patch, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "*** Update File: "):
			return strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))
		case strings.HasPrefix(line, "*** Add File: "):
			return strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: "))
		case strings.HasPrefix(line, "*** Delete File: "):
			return strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: "))
		case strings.HasPrefix(line, "*** Move to: "):
			return strings.TrimSpace(strings.TrimPrefix(line, "*** Move to: "))
		}
	}
	return ""
}

func firstStringValue(v interface{}) string {
	switch x := v.(type) {
	case string:
		if x != "" {
			return x
		}
	case map[string]interface{}:
		for _, value := range x {
			if s := firstStringValue(value); s != "" {
				return s
			}
		}
	case []interface{}:
		for _, value := range x {
			if s := firstStringValue(value); s != "" {
				return s
			}
		}
	}
	return ""
}
