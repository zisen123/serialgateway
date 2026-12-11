package main

import (
	"encoding/json"
	"fmt"
	"io"
)

// Exit codes shared by the CLI process and the JSON error envelope.
const (
	ExitOK      = 0
	ExitRemote  = 1 // remote or business failure reported by the gateway
	ExitUsage   = 2 // usage or configuration error
	ExitConnect = 3 // connection failure or timeout
	ExitPartial = 4 // multi-target run where only some targets failed
)

// CLIError is the machine-readable error carried in the JSON envelope.
type CLIError struct {
	Code    int    `json:"code"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

func (e *CLIError) Error() string { return e.Message }

func newError(code int, kind, msg, hint string) *CLIError {
	return &CLIError{Code: code, Kind: kind, Message: msg, Hint: hint}
}

func usageError(msg, hint string) *CLIError {
	return newError(ExitUsage, "usage", msg, hint)
}

func configError(msg, hint string) *CLIError {
	return newError(ExitUsage, "config", msg, hint)
}

func remoteError(msg, hint string) *CLIError {
	return newError(ExitRemote, "remote", msg, hint)
}

func connectError(msg, hint string) *CLIError {
	return newError(ExitConnect, "connect", msg, hint)
}

// Envelope is the stable JSON output shape.
type Envelope struct {
	OK     bool      `json:"ok"`
	Server string    `json:"server"`
	Device string    `json:"device"`
	Target string    `json:"target"`
	Data   any       `json:"data,omitempty"`
	Error  *CLIError `json:"error,omitempty"`
}

func writeJSONLine(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func reportError(err *CLIError, jsonMode bool, stdout, stderr io.Writer, server, device, target string) int {
	if jsonMode {
		writeJSONLine(stdout, Envelope{Server: server, Device: device, Target: target, Error: err})
	} else {
		fmt.Fprintf(stderr, "sgw: %s\n", err.Message)
		if err.Hint != "" {
			fmt.Fprintf(stderr, "hint: %s\n", err.Hint)
		}
	}
	return err.Code
}
