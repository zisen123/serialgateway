package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// parseSSE consumes the gateway's event stream. Every "data:" line outside a
// "done" event is a device output line; the done event carries the termination
// reason. A stream that ends without a done event reports "eof".
func parseSSE(r io.Reader, onLine func(string) error) (string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	event := ""
	var dataLines []string
	reason := ""
	sawDone := false

	flush := func() error {
		if event == "done" {
			payload := strings.Join(dataLines, "\n")
			if payload != "" {
				var done struct {
					Reason string `json:"reason"`
				}
				if err := json.Unmarshal([]byte(payload), &done); err != nil {
					return fmt.Errorf("解析 done 事件失败: %w", err)
				}
				reason = done.Reason
				sawDone = true
			}
		} else {
			for _, line := range dataLines {
				if err := onLine(line); err != nil {
					return err
				}
			}
		}
		event = ""
		dataLines = nil
		return nil
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := flush(); err != nil {
				return "", err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			field, value = line, ""
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if len(dataLines) > 0 || event != "" {
		if err := flush(); err != nil {
			return "", err
		}
	}
	if !sawDone {
		return "eof", nil
	}
	return reason, nil
}

func splitLines(text string) []string {
	if text == "" {
		return []string{}
	}
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return []string{}
	}
	return strings.Split(text, "\n")
}
