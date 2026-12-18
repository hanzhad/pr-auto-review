package cli

import (
	"encoding/json"
	"fmt"
	"io"
)

// HasJSONFlag reports whether args enable JSON output before "--".
func HasJSONFlag(args []string) bool {
	res := false
	for _, a := range args {
		if a == "--" {
			return res
		}
		if a == "--json" || a == "--json=true" {
			res = true
		} else if a == "--json=false" {
			res = false
		}
	}
	return res
}

// EnsureOnlyJSONFlag rejects any argument other than --json, --json=true, or --json=false.
func EnsureOnlyJSONFlag(args []string) error {
	for _, a := range args {
		if a != "--json" && a != "--json=true" && a != "--json=false" {
			return fmt.Errorf("unexpected argument: %s", a)
		}
	}
	return nil
}

// Fail writes an error envelope as JSON or plain text and returns exit code 1.
func Fail(wantJSON bool, stdout, stderr io.Writer, msg string) int {
	if wantJSON {
		WriteJSON(stdout, map[string]any{"ok": false, "error": msg})
	} else {
		fmt.Fprintf(stderr, "error: %s\n", msg)
	}
	return 1
}

// WriteJSON encodes payload as a single JSON line to w.
func WriteJSON(w io.Writer, payload any) { _ = json.NewEncoder(w).Encode(payload) }
