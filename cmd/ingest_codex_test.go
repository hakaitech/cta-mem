package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectJSONLFormat(t *testing.T) {
	dir := t.TempDir()

	codexPath := filepath.Join(dir, "codex.jsonl")
	if err := os.WriteFile(codexPath, []byte("{\"type\":\"session_meta\",\"timestamp\":\"2026-04-10T12:00:00Z\",\"payload\":{\"id\":\"12345678-1234-1234-1234-123456789abc\"}}\n"), 0644); err != nil {
		t.Fatalf("write codex jsonl: %v", err)
	}

	format, err := detectJSONLFormat(codexPath)
	if err != nil {
		t.Fatalf("detect codex format: %v", err)
	}
	if format != "codex" {
		t.Fatalf("expected codex format, got %q", format)
	}

	claudePath := filepath.Join(dir, "claude.jsonl")
	if err := os.WriteFile(claudePath, []byte("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"hello\"}}\n"), 0644); err != nil {
		t.Fatalf("write claude jsonl: %v", err)
	}

	format, err = detectJSONLFormat(claudePath)
	if err != nil {
		t.Fatalf("detect claude format: %v", err)
	}
	if format != "claude" {
		t.Fatalf("expected claude format, got %q", format)
	}
}

func TestParseCodexSession(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")

	lines := []string{
		"{\"type\":\"session_meta\",\"timestamp\":\"2026-04-10T12:00:00Z\",\"payload\":{\"id\":\"12345678-1234-1234-1234-123456789abc\",\"timestamp\":\"2026-04-10T12:00:00Z\",\"cwd\":\"/tmp\",\"model_provider\":\"openai\",\"cli_version\":\"1.0.0\"}}",
		"{\"type\":\"response_item\",\"timestamp\":\"2026-04-10T12:00:01Z\",\"payload\":{\"type\":\"message\",\"role\":\"developer\",\"content\":[{\"type\":\"input_text\",\"text\":\"skip\"}]}}",
		"{\"type\":\"response_item\",\"timestamp\":\"2026-04-10T12:00:02Z\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"User asks for help\"}]}}",
		"{\"type\":\"response_item\",\"timestamp\":\"2026-04-10T12:00:03Z\",\"payload\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Assistant reply\"}]}}",
		"{\"type\":\"response_item\",\"timestamp\":\"2026-04-10T12:00:04Z\",\"payload\":{\"type\":\"function_call\",\"name\":\"exec_command\",\"arguments\":\"{\\\"cmd\\\":\\\"ls -la\\\"}\"}}",
		"{\"type\":\"response_item\",\"timestamp\":\"2026-04-10T12:00:05Z\",\"payload\":{\"type\":\"function_call_output\",\"output\":\"command output that should remain short\"}}",
		"{\"type\":\"response_item\",\"timestamp\":\"2026-04-10T12:00:06Z\",\"payload\":{\"type\":\"reasoning\",\"content\":[]}}",
		"{\"type\":\"event_msg\",\"timestamp\":\"2026-04-10T12:00:07Z\",\"payload\":{\"text\":\"skip event\"}}",
	}

	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatalf("write session jsonl: %v", err)
	}

	name, turns, err := parseCodexSession(path)
	if err != nil {
		t.Fatalf("parse codex session: %v", err)
	}

	if name != "codex-20260410-12345678" {
		t.Fatalf("unexpected session name: %q", name)
	}
	if len(turns) != 3 {
		t.Fatalf("expected 3 turns, got %d", len(turns))
	}
	if turns[0].Role != "user" || turns[0].Text != "User asks for help" {
		t.Fatalf("unexpected user turn: %+v", turns[0])
	}
	if turns[1].Role != "assistant" || turns[1].Text != "Assistant reply" {
		t.Fatalf("unexpected assistant turn: %+v", turns[1])
	}
	if len(turns[1].ToolNames) != 1 || turns[1].ToolNames[0] != "exec_command" {
		t.Fatalf("unexpected assistant tools: %+v", turns[1])
	}
	if len(turns[1].ToolSummary) != 1 || turns[1].ToolSummary[0] != "exec_command: ls -la" {
		t.Fatalf("unexpected assistant tool summary: %+v", turns[1].ToolSummary)
	}
	if turns[2].Role != "tool_result" || turns[2].Text != "command output that should remain short" {
		t.Fatalf("unexpected tool result turn: %+v", turns[2])
	}
}

func TestSummarizeCodexToolInput(t *testing.T) {
	if got := summarizeCodexToolInput("exec_command", "{\"cmd\":\"echo hello\"}"); got != "echo hello" {
		t.Fatalf("unexpected exec summary: %q", got)
	}

	patch := "*** Begin Patch\n*** Update File: cmd/ingest.go\n@@\n-foo\n+bar\n*** End Patch\n"
	if got := summarizeCodexToolInput("apply_patch", patch); got != "cmd/ingest.go" {
		t.Fatalf("unexpected patch summary: %q", got)
	}

	if got := summarizeCodexToolInput("update_plan", "{\"plan\":[]}"); got != "plan update" {
		t.Fatalf("unexpected plan summary: %q", got)
	}
}
