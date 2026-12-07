package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap/zapcore"
)

// requestEvent is the extension's on_request event; see docs/n6k-server.md in
// duckdb-n6k-protocol.
type requestEvent struct {
	Kind       string   `json:"kind"`
	Catalog    string   `json:"catalog"`
	Link       int64    `json:"link"`
	Verb       string   `json:"verb"`
	Tables     []string `json:"tables"`
	Statements int64    `json:"statements"`
	Op         string   `json:"op"`
	SQL        string   `json:"sql"`
	Target     string   `json:"target"`
	DurationMs int64    `json:"duration_ms"`
	Rows       *int64   `json:"rows"`
	Bytes      int64    `json:"bytes"`
	Outcome    string   `json:"outcome"`
	EndedBy    string   `json:"ended_by"`
	ErrorType  string   `json:"error_type"`
	ErrorMsg   string   `json:"error_msg"`
}

var metadataOps = map[string]bool{
	"CATALOG_LIST": true,
	"SCHEMA_LIST":  true,
	"TABLES_LIST":  true,
	"TABLE_SCHEMA": true,
	"HAS_FUNCTION": true,
}

func (h *host) onRequest(raw string) error {
	var ev requestEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		return fmt.Errorf("on_request event: %w", err)
	}
	h.mu.Lock()
	sub := h.sub
	h.mu.Unlock()
	h.log.Log(requestLevel(ev), requestLine(sub, ev))
	return nil
}

func requestLevel(ev requestEvent) zapcore.Level {
	switch {
	case ev.Outcome == "error" && ev.ErrorType == "PermissionException":
		return zapcore.WarnLevel
	case ev.Outcome == "error":
		return zapcore.ErrorLevel
	case ev.Kind == "link", metadataOps[ev.Op]:
		return zapcore.DebugLevel
	}
	return zapcore.InfoLevel
}

func requestLine(sub string, ev requestEvent) string {
	var b strings.Builder
	if sub != "" {
		b.WriteString(sub + " ")
	}
	b.WriteString(ev.Catalog + " ")
	switch ev.Kind {
	case "statement":
		b.WriteString(ev.Verb)
		if len(ev.Tables) > 0 {
			b.WriteString(" " + strings.Join(ev.Tables, ", "))
		}
	case "link":
		fmt.Fprintf(&b, "transaction %d (%d statements)", ev.Link, ev.Statements)
	default:
		b.WriteString(ev.Op)
		switch {
		case ev.SQL != "":
			fmt.Fprintf(&b, " %q", ev.SQL)
		case ev.Target != "":
			b.WriteString(" " + ev.Target)
		}
	}
	d := time.Duration(ev.DurationMs) * time.Millisecond
	switch ev.Outcome {
	case "error":
		fmt.Fprintf(&b, " → %s in %v: %s", ev.ErrorType, d, ev.ErrorMsg)
	case "cancelled", "aborted":
		fmt.Fprintf(&b, " → %s by %s in %v", ev.Outcome, ev.EndedBy, d)
	default:
		var size []string
		if ev.Rows != nil {
			size = append(size, fmt.Sprintf("%d rows", *ev.Rows))
		}
		if ev.Kind != "statement" {
			size = append(size, byteSize(ev.Bytes))
		}
		b.WriteString(" → " + ev.Outcome)
		if len(size) > 0 {
			b.WriteString(" " + strings.Join(size, " / "))
		}
		fmt.Fprintf(&b, " in %v", d)
	}
	return b.String()
}
