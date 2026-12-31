package runnerd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestAGYStreamOutputCoalescesTextDeltasAndIncludesToolAndResultDiagnostics(t *testing.T) {
	stream := strings.Join([]string{
		`{"event":"init","init":{"model":"gemini-4-neon-high"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Checking "}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"https://gitslice.io"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"/cs/200df024eb"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":""}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":" now.\nNext "}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"line intact."}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command"}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","is_error":true,"error":"exit status 1"}}`,
		`{"event":"result","result":{"status":"FAILED","is_error":true,"response":"Could not push changeset"}}`,
	}, "\n") + "\n"

	var lines []string
	streamHarnessOutput(strings.NewReader(stream), "agy", "stdout", func(_, line string) {
		lines = append(lines, line)
	}, nil, nil, nil)

	want := []string{
		"[init] model=gemini-4-neon-high",
		"Checking https://gitslice.io/cs/200df024eb now.",
		"Next line intact.",
		"[step] tool: run_command",
		"[step] tool: run_command [error]: exit status 1",
		"[result] [FAILED] Could not push changeset",
	}
	assertStringSliceEqual(t, lines, want)
}

func TestHarnessStreamFormatterAGYTextDeltaEdgeCases(t *testing.T) {
	t.Run("preserves single-space deltas, indentation, and flushes on EOF", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"agent_response","text_delta":"  - item"}}`,
			`{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"agent_response","text_delta":" "}}`,
			`{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"agent_response","text_delta":"one\r\n\r\n  - item two"}}`,
			`{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"agent_response","text_delta":" trailing"}}`,
		}, "\n") + "\n"

		var lines []string
		streamHarnessOutput(strings.NewReader(stream), "agy", "stdout", func(_, line string) {
			lines = append(lines, line)
		}, nil, nil, nil)

		assertStringSliceEqual(t, lines, []string{
			"  - item one",
			"  - item two trailing",
		})
	})

	t.Run("flushes on step switch, DONE, plain line, and deduplicates same active step_index", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"First turn"}}`,
			`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response"}}`,
			`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"read_file"}}`,
			`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"read_file"}}`,
			`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","output":"ok"}}}`,
			`{"event":"step_update","step_update":{"step_index":3,"state":"ACTIVE","step_type":"tool","tool_info":{"name":"edit_file"}}}`,
			`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_info":{"name":"edit_file","output":"ok"}}}`,
			`{"event":"step_update","step_update":{"step_index":4,"state":"ACTIVE","step_type":"agent_response","text_delta":"Mid sentence"}}`,
			`plain stdout line`,
			`{"event":"step_update","step_update":{"step_index":5,"state":"ACTIVE","step_type":"agent_response","text_delta":"Turn A"}}`,
			`{"event":"step_update","step_update":{"step_index":6,"state":"ACTIVE","step_type":"agent_response","text_delta":"Turn B"}}`,
		}, "\n") + "\n"

		var lines []string
		streamHarnessOutput(strings.NewReader(stream), "agy", "stdout", func(_, line string) {
			lines = append(lines, line)
		}, nil, nil, nil)

		assertStringSliceEqual(t, lines, []string{
			"First turn",
			"[step] tool: read_file",
			"[step] tool: edit_file",
			"Mid sentence",
			"plain stdout line",
			"Turn A",
			"Turn B",
		})
	})

	t.Run("does not suppress repeated tool calls without step_index", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool","tool_name":"run_command"}}`,
			`{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool","tool_name":"run_command"}}`,
		}, "\n") + "\n"

		var lines []string
		streamHarnessOutput(strings.NewReader(stream), "agy", "stdout", func(_, line string) {
			lines = append(lines, line)
		}, nil, nil, nil)

		assertStringSliceEqual(t, lines, []string{
			"[step] tool: run_command",
			"[step] tool: run_command",
		})
	})

	t.Run("flushes oversized single-line text_delta at safety cap", func(t *testing.T) {
		f := NewHarnessStreamFormatter("agy")
		chunk := strings.Repeat("a", maxBufferedAGYTextDeltaBytes)
		got := f.FormatLine(`{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"agent_response","text_delta":"` + chunk + `"}}`)
		if len(got) != 1 || got[0] != chunk {
			t.Fatalf("expected safety-cap flush of %d bytes, got %d lines", len(chunk), len(got))
		}
		if rem := f.Flush(); len(rem) != 0 {
			t.Fatalf("expected empty buffer after cap flush, got %v", rem)
		}
	})
}

func TestFormatHarnessStreamLineAGYToolsErrorsAndResults(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "active tool with tool_name",
			raw:  `{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool","tool_name":"run_command"}}`,
			want: "[step] tool: run_command",
		},
		{
			name: "active tool with tool_info.name fallback",
			raw:  `{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool","tool_info":{"name":"read_file"}}}`,
			want: "[step] tool: read_file",
		},
		{
			name: "active tool without name falls back cleanly",
			raw:  `{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool"}}`,
			want: "[step] tool",
		},
		{
			name: "done tool without error is silent",
			raw:  `{"event":"step_update","step_update":{"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","output":"ok"}}}`,
			want: "",
		},
		{
			name: "done tool with is_error and error message",
			raw:  `{"event":"step_update","step_update":{"state":"DONE","step_type":"tool","tool_name":"run_command","is_error":true,"error":"exit status 2"}}`,
			want: "[step] tool: run_command [error]: exit status 2",
		},
		{
			name: "failed tool with tool_info.error",
			raw:  `{"event":"step_update","step_update":{"state":"FAILED","step_type":"tool","tool_name":"edit_file","tool_info":{"name":"edit_file","error":"target not found\nin file.go"}}}`,
			want: "[step] tool: edit_file [failed]: target not found in file.go",
		},
		{
			name: "done tool with tool_info.is_error falls back to tool_info.output snippet",
			raw:  `{"event":"step_update","step_update":{"state":"DONE","step_type":"tool","tool_info":{"name":"run_command","is_error":true,"output":"permission denied\ndetails"}}}`,
			want: "[step] tool: run_command [error]: permission denied details",
		},
		{
			name: "denied tool without explicit error text",
			raw:  `{"event":"step_update","step_update":{"state":"DENIED","step_type":"tool","tool_name":"run_command"}}`,
			want: "[step] tool: run_command [denied]",
		},
		{
			name: "success result with response unchanged",
			raw:  `{"event":"result","result":{"status":"SUCCESS","response":"Done"}}`,
			want: "[result] Done",
		},
		{
			name: "success result without response unchanged",
			raw:  `{"event":"result","result":{"status":"SUCCESS"}}`,
			want: "[result] SUCCESS",
		},
		{
			name: "failed result with non-empty response surfaces status",
			raw:  `{"event":"result","result":{"status":"FAILED","response":"Max turns reached"}}`,
			want: "[result] [FAILED] Max turns reached",
		},
		{
			name: "error result with is_error and response surfaces status",
			raw:  `{"event":"result","result":{"status":"ERROR","is_error":true,"response":"Rate limit exceeded"}}`,
			want: "[result] [ERROR] Rate limit exceeded",
		},
		{
			name: "success status with is_error true still surfaces error",
			raw:  `{"event":"result","result":{"status":"SUCCESS","is_error":true,"response":"Partial output"}}`,
			want: "[result] [SUCCESS, error] Partial output",
		},
		{
			name: "non-success partial status with is_error surfaces both",
			raw:  `{"event":"result","result":{"status":"PARTIAL","is_error":true,"response":"Timed out"}}`,
			want: "[result] [PARTIAL, error] Timed out",
		},
		{
			name: "result with error and response surfaces both",
			raw:  `{"event":"result","result":{"status":"FAILED","is_error":true,"error":"tool denied","response":"Partial output"}}`,
			want: "[result] [FAILED] tool denied | Partial output",
		},
		{
			name: "result with only is_error true",
			raw:  `{"event":"result","result":{"is_error":true}}`,
			want: "[result] [error]",
		},
		{
			name: "top-level error event formatted cleanly",
			raw:  `{"event":"error","error":{"message":"permission auto-denied"}}`,
			want: "[error] permission auto-denied",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatHarnessStreamLine("agy", tc.raw); got != tc.want {
				t.Fatalf("FormatHarnessStreamLine = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExecuteAgentJobAGYCoalescesDeltasAndMasksSplitSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake harness test is unix-only")
	}

	dir := t.TempDir()
	fakeAgy := filepath.Join(dir, "fake-agy")
	script := `#!/bin/sh
set -eu
printf '%s\n' '{"event":"init","init":{"conversation_id":"conv-stream-1","model":"gemini-4-neon-high"}}'
printf '%s\n' '{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Opened https://gitslice.io"}}'
printf '%s\n' '{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"/cs/abc1234567 with token gsk_split_"}}'
printf '%s\n' '{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"secret_value\n"}}'
printf '%s\n' '{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command"}}'
printf '%s\n' '{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","is_error":true,"error":"command exited 1"}}'
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"All done"}}'
exit 0
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var stdoutLines []string
	res := ExecuteAgentJob(context.Background(), AgentExecOptions{
		RunID:             "arun_agy_stream_coalesce",
		Harness:           "agy",
		EnabledHarnesses:  []string{"agy"},
		SkipWorkspaceInit: true,
		GSToken:           "gsk_split_secret_value",
		ServerAddr:        "127.0.0.1:50051",
		BinOverrides:      map[string]string{"agy": fakeAgy},
		OnLogLine: func(stream, line string) {
			if stream == "stdout" {
				mu.Lock()
				stdoutLines = append(stdoutLines, line)
				mu.Unlock()
			}
		},
	})
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("ExecuteAgentJob failed: %+v", res)
	}

	joined := strings.Join(stdoutLines, "\n")
	if strings.Contains(joined, "gsk_split_secret_value") {
		t.Fatalf("split secret leaked into logs:\n%s", joined)
	}
	for _, want := range []string{
		"[init] model=gemini-4-neon-high",
		"Opened https://gitslice.io/cs/abc1234567 with token ***",
		"[step] tool: run_command",
		"[step] tool: run_command [error]: command exited 1",
		"[result] All done",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected log line %q in:\n%s", want, joined)
		}
	}
}

func assertStringSliceEqual(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d lines:\n%s\nwant %d lines:\n%s", len(got), strings.Join(got, "\n"), len(want), strings.Join(want, "\n"))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line[%d] = %q, want %q\nall lines:\n%s", i, got[i], want[i], strings.Join(got, "\n"))
		}
	}
}
