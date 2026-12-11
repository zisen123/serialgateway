package main

import (
	"reflect"
	"strings"
	"testing"
)

func collectSSE(t *testing.T, input string) ([]string, string, error) {
	t.Helper()
	var lines []string
	reason, err := parseSSE(strings.NewReader(input), func(line string) error {
		lines = append(lines, line)
		return nil
	})
	return lines, reason, err
}

func TestParseSSE(t *testing.T) {
	input := "data: hello\ndata: world\n\nevent: done\ndata: {\"reason\":\"silence\"}\n\n"
	lines, reason, err := collectSSE(t, input)
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if !reflect.DeepEqual(lines, []string{"hello", "world"}) {
		t.Fatalf("lines = %v", lines)
	}
	if reason != "silence" {
		t.Fatalf("reason = %q, want silence", reason)
	}
}

func TestParseSSESeparateBlocks(t *testing.T) {
	input := "data: one\n\ndata: two\n\nevent: done\ndata: {\"reason\":\"timeout\"}\n\n"
	lines, reason, err := collectSSE(t, input)
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if !reflect.DeepEqual(lines, []string{"one", "two"}) {
		t.Fatalf("lines = %v", lines)
	}
	if reason != "timeout" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestParseSSECRLFAndComments(t *testing.T) {
	input := ": keep-alive\r\ndata: a\r\n\r\nevent: done\r\ndata: {\"reason\":\"silence\"}\r\n\r\n"
	lines, reason, err := collectSSE(t, input)
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if !reflect.DeepEqual(lines, []string{"a"}) {
		t.Fatalf("lines = %v", lines)
	}
	if reason != "silence" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestParseSSEWithoutDone(t *testing.T) {
	lines, reason, err := collectSSE(t, "data: tail")
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if !reflect.DeepEqual(lines, []string{"tail"}) {
		t.Fatalf("lines = %v", lines)
	}
	if reason != "eof" {
		t.Fatalf("reason = %q, want eof", reason)
	}
}

func TestParseSSEEmptyDataLine(t *testing.T) {
	lines, _, err := collectSSE(t, "data:\ndata: x\n\n")
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if !reflect.DeepEqual(lines, []string{"", "x"}) {
		t.Fatalf("lines = %v", lines)
	}
}

func TestParseSSEInvalidDone(t *testing.T) {
	_, _, err := collectSSE(t, "event: done\ndata: not-json\n\n")
	if err == nil {
		t.Fatal("expected error for invalid done payload")
	}
}

func TestSplitLines(t *testing.T) {
	tests := []struct {
		input string
		want  []string
	}{
		{"", []string{}},
		{"one", []string{"one"}},
		{"one\n", []string{"one"}},
		{"one\ntwo", []string{"one", "two"}},
		{"\n", []string{}},
	}
	for _, tc := range tests {
		got := splitLines(tc.input)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("splitLines(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}
